package main

import (
	"context"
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
	maxLag := fs.Uint64("max-lag", backup.DefaultMaxLag, "maximum difference between local and replica Litestream transaction IDs")
	timeout := fs.Duration("timeout", backup.DefaultTimeout, "time limit for reading local and replica positions")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	res, err := backup.Check(ctx, backup.CheckOptions{
		DBPath:         dbPath,
		LitestreamPath: *litestreamPath,
		ConfigPath:     *config,
		MaxLag:         *maxLag,
		Timeout:        *timeout,
	})
	if res.HasPositions {
		if _, writeErr := fmt.Fprintf(stdout, "local_txid=%016x replica_txid=%016x lag=%d\n", res.LocalTXID, res.ReplicaTXID, res.Lag); writeErr != nil {
			return writeErr
		}
	}
	return err
}
