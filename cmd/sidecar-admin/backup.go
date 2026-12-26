package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

const backupOutputLimit = 8 << 20

func backupCommand(ctx context.Context, stdout io.Writer, dbPath string, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "check":
			return backupCheck(ctx, stdout, dbPath, args[1:])
		case "verify":
			return backupVerify(ctx, stdout, dbPath, args[1:])
		}
	}
	return errors.New("backup requires a subcommand: check or verify")
}

func backupCheck(ctx context.Context, stdout io.Writer, dbPath string, args []string) error {
	fs := flag.NewFlagSet("backup check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	litestreamPath := fs.String("litestream", "/usr/local/bin/litestream", "absolute path to the Litestream executable")
	config := fs.String("config", "/etc/litestream.yml", "Litestream configuration file")
	maxLag := fs.Uint64("max-lag", 5, "maximum difference between local and replica Litestream transaction IDs")
	timeout := fs.Duration("timeout", 20*time.Second, "time limit for reading local and replica positions")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	if *timeout <= 0 || *config == "" || *config == "-" {
		return errors.New("backup check requires a configuration file and a positive timeout")
	}
	if !filepath.IsAbs(*litestreamPath) {
		return errors.New("backup check requires an absolute Litestream executable path")
	}
	path, err := filepath.Abs(dbPath)
	if err != nil {
		return fmt.Errorf("backup check: resolve database path: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	var status []struct {
		State string `json:"status"`
		TXID  string `json:"local_txid"`
	}
	if readErr := readLitestreamJSON(ctx, *litestreamPath, path, &status, "status", "-config", *config, "-json", path); readErr != nil {
		return fmt.Errorf("backup check: read local replication status: %w", readErr)
	}
	if len(status) != 1 || status[0].State != "ok" {
		return errors.New("backup check: local replication position is unavailable")
	}
	local, err := parseBackupTXID(status[0].TXID)
	if err != nil {
		return fmt.Errorf("backup check: local replication position: %w", err)
	}

	var files []struct {
		MaxTXID string `json:"max_txid"`
	}
	if readErr := readLitestreamJSON(ctx, *litestreamPath, path, &files, "ltx", "-config", *config, "-json", "-level=all", path); readErr != nil {
		return fmt.Errorf("backup check: read replica LTX files: %w", readErr)
	}
	if len(files) == 0 {
		return errors.New("backup check: replica has no LTX files")
	}
	var replica uint64
	for _, file := range files {
		txid, parseErr := parseBackupTXID(file.MaxTXID)
		if parseErr != nil {
			return fmt.Errorf("backup check: replica LTX file: %w", parseErr)
		}
		replica = max(replica, txid)
	}
	// The replica can catch up or advance after the local position was read.
	var lag uint64
	if local > replica {
		lag = local - replica
	}
	if _, writeErr := fmt.Fprintf(stdout, "local_txid=%016x replica_txid=%016x lag=%d\n", local, replica, lag); writeErr != nil {
		return writeErr
	}
	if lag > *maxLag {
		return fmt.Errorf("backup check: replica lag %d exceeds %d", lag, *maxLag)
	}
	return nil
}

func parseBackupTXID(raw string) (uint64, error) {
	txid, err := strconv.ParseUint(raw, 16, 64)
	if err != nil || txid == 0 {
		return 0, errors.New("invalid Litestream transaction ID")
	}
	return txid, nil
}

func readLitestreamJSON(ctx context.Context, executable, dbPath string, out any, args ...string) error {
	cmd := exec.CommandContext(ctx, executable, args...)
	// A shell attached to the running container may not inherit defaults
	// exported by the entrypoint before it starts Litestream.
	cmd.Env = append(cmd.Environ(),
		"SIDECAR_DB="+dbPath,
		"SIDECAR_BACKUP_PATH="+envOrDefault("SIDECAR_BACKUP_PATH", "sidecar"),
		"SIDECAR_BACKUP_REGION="+envOrDefault("SIDECAR_BACKUP_REGION", "auto"),
		"SIDECAR_BACKUP_RETENTION="+envOrDefault("SIDECAR_BACKUP_RETENTION", "168h"),
	)
	var stdout backupOutput
	cmd.Stdout = &stdout
	// The check reports the failing operation and exit status. Litestream's
	// own diagnostics can include details about the replica configuration.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err := json.Unmarshal(stdout.buffer.Bytes(), out); err != nil {
		return errors.New("invalid Litestream JSON output")
	}
	return nil
}

type backupOutput struct{ buffer bytes.Buffer }

func (o *backupOutput) Write(p []byte) (int, error) {
	if len(p) > backupOutputLimit-o.buffer.Len() {
		return 0, errors.New("replication command output exceeds 8 MiB")
	}
	return o.buffer.Write(p)
}
