package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/OneBusAway/sidecar/internal/store/sqlite"
)

func backupVerify(ctx context.Context, stdout io.Writer, dbPath string, args []string) error {
	fs := flag.NewFlagSet("backup verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", 2*time.Minute, "time limit for verifying the restored database")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	if *timeout <= 0 {
		return errors.New("backup verify requires a positive timeout")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	version, err := sqlite.VerifyBackup(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("backup verify: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "schema_version=%d integrity=ok foreign_keys=ok\n", version)
	return err
}
