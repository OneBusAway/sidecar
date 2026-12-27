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
const ghostBusExportUsage = "usage: ghostbus export --region N [--since RFC3339] [--before RFC3339]"

func ghostBusCmd(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	const usage = ghostBusExportUsage + " [--format csv|geojson]"
	if len(args) == 0 || args[0] != "export" {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet("ghostbus export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "csv", "report export format: csv or geojson")
	regionID := fs.Int64("region", 0, "region id to export")
	since := fs.String("since", "", "only reports created at or after this RFC 3339 instant")
	before := fs.String("before", "", "only reports created before this RFC 3339 instant")
	if err := parseFlagSet(fs, args[1:]); err != nil {
		return err
	}
	// flag.Parse stops at the first non-flag argument, so trailing
	// positionals would otherwise be silently ignored -- and a typo like a
	// misspelled flag would export anyway.
	if fs.NArg() != 0 {
		return errors.New(usage)
	}
	// Test presence, not the value: 0 is a real region (Tampa Bay).
	if !visitedFlags(fs)["region"] {
		return errors.New(usage)
	}
	if *format != "csv" && *format != "geojson" {
		return errors.New("ghostbus export: --format must be csv or geojson")
	}
	region, err := store.Regions().Get(ctx, *regionID)
	if err != nil {
		return fmt.Errorf("region %d: %w", *regionID, err)
	}
	window, err := ghostbus.ParseExportWindow(*since, *before)
	if err != nil {
		return err
	}
	err = store.GhostBus().ExportWindowSnapshot(ctx, *regionID, window, func(counts map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
		pages := func(yield func([]ghostbus.Report) error) error {
			return exportPages(nextPage, func(report ghostbus.Report) int64 { return report.ID }, yield)
		}
		if *format == "geojson" {
			return ghostbus.StreamReportsGeoJSON(stdout, counts, pages)
		}
		return ghostbus.StreamReportsCSV(stdout, region, counts, pages)
	})
	if err != nil {
		return fmt.Errorf("ghostbus export: %w", err)
	}
	return nil
}
