// Package backup implements read-only Litestream replication lag checks and
// background monitoring for Sidecar.
package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// Default settings shared by the CLI and the background monitor.
const (
	DefaultLitestreamPath        = "/usr/local/bin/litestream"
	DefaultConfigPath            = "/etc/litestream.yml"
	DefaultMaxLag         uint64 = 5
	DefaultTimeout               = 20 * time.Second
	DefaultCheckInterval         = 20 * time.Minute

	outputLimit = 8 << 20
)

// CommandRunner executes a Litestream command and returns its stdout.
// When nil in CheckOptions, Check invokes the executable directly with
// exec.CommandContext.
type CommandRunner func(ctx context.Context, executable, dbPath string, args ...string) ([]byte, error)

// CheckOptions configures a read-only Litestream replication lag check.
type CheckOptions struct {
	DBPath         string
	LitestreamPath string
	ConfigPath     string
	MaxLag         uint64
	Timeout        time.Duration
	RunCommand     CommandRunner
}

// Result holds the local and replica Litestream transaction positions observed
// by Check. HasPositions is true whenever both positions were read, including
// when Lag exceeds MaxLag.
type Result struct {
	LocalTXID    uint64
	ReplicaTXID  uint64
	Lag          uint64
	HasPositions bool
}

// Check runs a read-only Litestream lag check comparing the latest local
// transaction ID against the highest replica transaction ID across all
// compaction levels.
func Check(ctx context.Context, opts CheckOptions) (Result, error) {
	if opts.Timeout <= 0 || opts.ConfigPath == "" || opts.ConfigPath == "-" {
		return Result{}, errors.New("backup check requires a configuration file and a positive timeout")
	}
	if !filepath.IsAbs(opts.LitestreamPath) {
		return Result{}, errors.New("backup check requires an absolute Litestream executable path")
	}
	path, err := filepath.Abs(opts.DBPath)
	if err != nil {
		return Result{}, fmt.Errorf("backup check: resolve database path: %w", err)
	}
	checkCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	runner := opts.RunCommand
	if runner == nil {
		runner = runLitestream
	}

	var status []struct {
		State string `json:"status"`
		TXID  string `json:"local_txid"`
	}
	if readErr := readLitestreamJSON(checkCtx, runner, opts.LitestreamPath, path, &status, "status", "-config", opts.ConfigPath, "-json", path); readErr != nil {
		return Result{}, fmt.Errorf("backup check: read local replication status: %w", readErr)
	}
	if len(status) != 1 || status[0].State != "ok" {
		return Result{}, errors.New("backup check: local replication position is unavailable")
	}
	local, err := parseTXID(status[0].TXID)
	if err != nil {
		return Result{}, fmt.Errorf("backup check: local replication position: %w", err)
	}

	var files []struct {
		MaxTXID string `json:"max_txid"`
	}
	if readErr := readLitestreamJSON(checkCtx, runner, opts.LitestreamPath, path, &files, "ltx", "-config", opts.ConfigPath, "-json", "-level=all", path); readErr != nil {
		return Result{}, fmt.Errorf("backup check: read replica LTX files: %w", readErr)
	}
	if len(files) == 0 {
		return Result{}, errors.New("backup check: replica has no LTX files")
	}
	var replica uint64
	for _, file := range files {
		txid, parseErr := parseTXID(file.MaxTXID)
		if parseErr != nil {
			return Result{}, fmt.Errorf("backup check: replica LTX file: %w", parseErr)
		}
		replica = max(replica, txid)
	}
	// The replica can catch up or advance after the local position was read.
	var lag uint64
	if local > replica {
		lag = local - replica
	}
	res := Result{
		LocalTXID:    local,
		ReplicaTXID:  replica,
		Lag:          lag,
		HasPositions: true,
	}
	if lag > opts.MaxLag {
		return res, fmt.Errorf("backup check: replica lag %d exceeds %d", lag, opts.MaxLag)
	}
	return res, nil
}

func parseTXID(raw string) (uint64, error) {
	txid, err := strconv.ParseUint(raw, 16, 64)
	if err != nil || txid == 0 {
		return 0, errors.New("invalid Litestream transaction ID")
	}
	return txid, nil
}

func readLitestreamJSON(ctx context.Context, runner CommandRunner, executable, dbPath string, out any, args ...string) error {
	raw, err := runner(ctx, executable, dbPath, args...)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if unmarshalErr := json.Unmarshal(raw, out); unmarshalErr != nil {
		return errors.New("invalid Litestream JSON output")
	}
	return nil
}

func runLitestream(ctx context.Context, executable, dbPath string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	// A shell attached to the running container may not inherit defaults
	// exported by the entrypoint before it starts Litestream.
	cmd.Env = append(cmd.Environ(),
		"SIDECAR_DB="+dbPath,
		"SIDECAR_BACKUP_PATH="+envOrDefault("SIDECAR_BACKUP_PATH", "sidecar"),
		"SIDECAR_BACKUP_REGION="+envOrDefault("SIDECAR_BACKUP_REGION", "auto"),
		"SIDECAR_BACKUP_RETENTION="+envOrDefault("SIDECAR_BACKUP_RETENTION", "168h"),
	)
	var stdout limitedOutput
	cmd.Stdout = &stdout
	// The check reports the failing operation and exit status. Litestream's
	// own diagnostics can include details about the replica configuration.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return stdout.buffer.Bytes(), nil
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type limitedOutput struct{ buffer bytes.Buffer }

func (o *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > outputLimit-o.buffer.Len() {
		return 0, errors.New("replication command output exceeds 8 MiB")
	}
	return o.buffer.Write(p)
}
