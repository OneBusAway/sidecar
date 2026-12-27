package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/store/sqlite"
)

// ghostBusCmd dispatches the ghostbus subcommands (export only, this
// slice). The CSV is the agency-facing read surface -- there is
// deliberately no rider-facing read API (spec §8).
const ghostBusExportUsage = "usage: ghostbus export --region N [--since RFC3339] [--before RFC3339] [--route-id ID] [--stop-id ID]"

func ghostBusCmd(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	if len(args) == 0 || args[0] != "export" {
		return errors.New(ghostBusExportUsage)
	}
	fs := flag.NewFlagSet("ghostbus export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	regionID := fs.Int64("region", 0, "region id to export")
	since := fs.String("since", "", "only reports created at or after this RFC 3339 instant")
	before := fs.String("before", "", "only reports created before this RFC 3339 instant")
	routeID := fs.String("route-id", "", "only reports with this exact route ID")
	stopID := fs.String("stop-id", "", "only reports with this exact stop ID")
	if err := parseFlagSet(fs, args[1:]); err != nil {
		return err
	}
	// flag.Parse stops at the first non-flag argument, so trailing
	// positionals would otherwise be silently ignored -- and a typo like a
	// misspelled flag would export anyway.
	if fs.NArg() != 0 {
		return errors.New(ghostBusExportUsage)
	}
	// Test presence, not the value: 0 is a real region (Tampa Bay).
	if !visitedFlags(fs)["region"] {
		return errors.New(ghostBusExportUsage)
	}
	region, err := store.Regions().Get(ctx, *regionID)
	if err != nil {
		return fmt.Errorf("region %d: %w", *regionID, err)
	}
	window, err := ghostbus.ParseExportWindow(*since, *before)
	if err != nil {
		return err
	}
	window, err = window.WithLocation(*routeID, *stopID)
	if err != nil {
		return err
	}
	err = store.GhostBus().ExportWindowSnapshot(ctx, *regionID, window, func(counts map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
		return ghostbus.StreamReportsCSV(stdout, region, counts, func(yield func([]ghostbus.Report) error) error {
			return exportPages(nextPage, func(report ghostbus.Report) int64 { return report.ID }, yield)
		})
	})
	if err != nil {
		return fmt.Errorf("ghostbus export: %w", err)
	}
	return nil
}
