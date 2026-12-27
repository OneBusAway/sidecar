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

func workerCommand(ctx context.Context, stdout io.Writer, dbPath string, args []string) error {
	const cmd = "worker leases"
	if len(args) == 0 || args[0] != "leases" {
		return errors.New("worker requires the leases subcommand")
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	required := fs.String("require", "", "worker name whose lease must be held")
	if err := parseSubcommandFlags(fs, args[1:]); err != nil {
		return err
	}
	store, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		return fmt.Errorf("%s: open database: %w", cmd, err)
	}
	defer func() { _ = store.Close() }()

	rows, err := store.ListWorkerLeases(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	now := time.Now()
	requiredHeld := *required == ""
	for _, row := range rows {
		state := "expired"
		if row.ExpiresAt.After(now) {
			state = "held"
			requiredHeld = requiredHeld || row.Name == *required
		}
		if _, err := fmt.Fprintf(stdout, "%s\tstate=%s\texpires_at=%s\n",
			row.Name, state, row.ExpiresAt.UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if !requiredHeld {
		return fmt.Errorf("%s: required worker %q does not hold a current lease", cmd, *required)
	}
	return nil
}
