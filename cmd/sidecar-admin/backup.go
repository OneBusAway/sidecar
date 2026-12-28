package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/OneBusAway/sidecar/internal/backup"
)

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
	litestreamPath := fs.String("litestream", backup.DefaultLitestreamPath, "absolute path to the Litestream executable")
	config := fs.String("config", backup.DefaultConfigPath, "Litestream configuration file")
	format := fs.String("format", "text", "check output format: text or json")
	maxLag := fs.Uint64("max-lag", backup.DefaultMaxLag, "maximum difference between local and replica Litestream transaction IDs")
	timeout := fs.Duration("timeout", backup.DefaultTimeout, "time limit for reading local and replica positions")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	if *format != "text" && *format != "json" {
		return errors.New("backup check: --format must be text or json")
	}
	res, err := backup.Check(ctx, backup.CheckOptions{
		DBPath:         dbPath,
		LitestreamPath: *litestreamPath,
		ConfigPath:     *config,
		MaxLag:         *maxLag,
		Timeout:        *timeout,
	})
	if *format == "json" {
		if writeErr := writeBackupCheckJSON(stdout, res, *maxLag, err == nil); writeErr != nil {
			return writeErr
		}
		return err
	}
	if res.HasPositions {
		if _, writeErr := fmt.Fprintf(stdout, "local_txid=%016x replica_txid=%016x lag=%d\n", res.LocalTXID, res.ReplicaTXID, res.Lag); writeErr != nil {
			return writeErr
		}
	}
	return err
}

func writeBackupCheckJSON(stdout io.Writer, res backup.Result, maxLag uint64, healthy bool) error {
	out := struct {
		Healthy     bool    `json:"healthy"`
		MaxLag      uint64  `json:"max_lag"`
		LocalTXID   *string `json:"local_txid"`
		ReplicaTXID *string `json:"replica_txid"`
		Lag         *uint64 `json:"lag"`
	}{Healthy: healthy, MaxLag: maxLag}
	if res.HasPositions {
		local := fmt.Sprintf("%016x", res.LocalTXID)
		replica := fmt.Sprintf("%016x", res.ReplicaTXID)
		out.LocalTXID = &local
		out.ReplicaTXID = &replica
		out.Lag = &res.Lag
	}
	return json.NewEncoder(stdout).Encode(out)
}
