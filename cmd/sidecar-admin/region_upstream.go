package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/store/sqlite"
)

func regionCheckUpstream(ctx context.Context, stdout io.Writer, dbPath string, args []string) error {
	const cmd = "region check-upstream"
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	id := fs.Int64("id", -1, "region ID (required)")
	expected := fs.String("expect-agency", "", "require this agency ID instead of the region's default")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	if *id < 0 {
		return errors.New(cmd + ": --id must be a non-negative region ID")
	}
	store, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		return fmt.Errorf("%s: open database: %w", cmd, err)
	}
	defer func() { _ = store.Close() }()

	region, err := store.Regions().Get(ctx, *id)
	if err != nil {
		return fmt.Errorf("%s: %d: %w", cmd, *id, err)
	}
	agencies, err := obaapi.CheckAgencyCoverage(ctx, region, os.Getenv("SIDECAR_OBA_API_KEY"))
	if err != nil {
		return fmt.Errorf("%s: region %d: %w", cmd, *id, err)
	}
	agencyID := *expected
	if agencyID == "" {
		agencyID = region.DefaultAgencyID
	}
	if agencyID != "" && !slices.ContainsFunc(agencies, func(a obaapi.Agency) bool { return a.ID == agencyID }) {
		return fmt.Errorf("%s: region %d upstream did not report agency %q", cmd, *id, agencyID)
	}
	if len(agencies) == 0 {
		return fmt.Errorf("%s: region %d upstream did not report any agencies", cmd, *id)
	}
	_, err = fmt.Fprintf(stdout, "region_id=%d agency_count=%d\n", *id, len(agencies))
	return err
}
