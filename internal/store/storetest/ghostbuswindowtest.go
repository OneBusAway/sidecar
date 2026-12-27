package storetest

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
)

// testGhostBusExportWindowBounds pins the ExportWindow contract on every
// export read: Since is inclusive and Before is exclusive, both on whole
// seconds of created_at, and ListForExport, ListForExportPage and
// ExportWindowSnapshot (its trip counts and its pages) apply the same
// window. A nil Before leaves the window open-ended.
func testGhostBusExportWindowBounds(t *testing.T, newStore newGhostBusStoreFunc) {
	repo, regionsRepo := newStore(t)
	ctx := context.Background()
	regionID := createGhostBusRegion(t, regionsRepo)
	putStoretestRegion(t, regionsRepo, 2)
	since, before := base, base.Add(time.Hour)

	ids := map[string]int64{}
	create := func(name string, region int64, trip string, at time.Time) {
		t.Helper()
		in := ghostBusFixture(region, "tok_window_"+name, "user-"+name, trip, 1000)
		in.RouteIdentifier = trip
		rep, err := repo.Create(ctx, in, at)
		if err != nil {
			t.Fatalf("Create(%s): %v", name, err)
		}
		ids[name] = rep.ID
	}
	create("before-since", regionID, "trip-a", since.Add(-time.Second))
	create("at-since", regionID, "trip-a", since)
	create("last-in", regionID, "trip-b", before.Add(-time.Second))
	create("at-before", regionID, "trip-a", before)
	create("after", regionID, "trip-c", before.Add(time.Hour))
	create("foreign", 2, "trip-a", since.Add(30*time.Minute))

	beforeUnix := before.Unix()
	window := ghostbus.ExportWindow{Since: since.Unix(), Before: &beforeUnix}
	wantIDs := []int64{ids["at-since"], ids["last-in"]}
	wantCounts := map[ghostbus.TripKey]int{
		{TripIdentifier: "trip-a", ServiceDate: 1000}: 1,
		{TripIdentifier: "trip-b", ServiceDate: 1000}: 1,
	}

	all, err := repo.ListForExport(ctx, regionID, window)
	if err != nil {
		t.Fatalf("ListForExport: %v", err)
	}
	if got := ghostBusIDs(all); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("ListForExport(window) ids = %v, want %v (at-since, last-in)", got, wantIDs)
	}

	filteredWindow, err := window.WithLocation("trip-a", "")
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := repo.ListForExport(ctx, regionID, filteredWindow)
	if err != nil || len(filtered) != 1 || filtered[0].ID != ids["at-since"] {
		t.Errorf("ListForExport(route and bounds) ids = %v, err = %v", ghostBusIDs(filtered), err)
	}

	first, err := repo.ListForExportPage(ctx, regionID, window, 0, 1)
	if err != nil {
		t.Fatalf("ListForExportPage(first): %v", err)
	}
	rest, err := repo.ListForExportPage(ctx, regionID, window, ids["at-since"], 10)
	if err != nil {
		t.Fatalf("ListForExportPage(rest): %v", err)
	}
	if got := append(ghostBusIDs(first), ghostBusIDs(rest)...); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("ListForExportPage(window) ids = %v, want %v", got, wantIDs)
	}

	var counts map[ghostbus.TripKey]int
	var paged []int64
	err = repo.ExportWindowSnapshot(ctx, regionID, window, func(c map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
		counts = c
		page, pageErr := nextPage(0, 10)
		if pageErr != nil {
			return pageErr
		}
		paged = ghostBusIDs(page)
		return nil
	})
	if err != nil {
		t.Fatalf("ExportWindowSnapshot(window): %v", err)
	}
	if !reflect.DeepEqual(counts, wantCounts) {
		t.Errorf("ExportWindowSnapshot(window) counts = %v, want %v", counts, wantCounts)
	}
	if !reflect.DeepEqual(paged, wantIDs) {
		t.Errorf("ExportWindowSnapshot(window) page ids = %v, want %v", paged, wantIDs)
	}

	ranked, rankErr := repo.TripReportCounts(ctx, regionID, window)
	if rankErr != nil || !reflect.DeepEqual(ranked, wantCounts) {
		t.Errorf("TripReportCounts(window) = %v, %v; want %v", ranked, rankErr, wantCounts)
	}

	// Without Before, at-before and after are back in both counts and pages.
	open := ghostbus.ExportWindow{Since: since.Unix()}
	wantOpenIDs := []int64{ids["at-since"], ids["last-in"], ids["at-before"], ids["after"]}
	wantOpenCounts := map[ghostbus.TripKey]int{
		{TripIdentifier: "trip-a", ServiceDate: 1000}: 2,
		{TripIdentifier: "trip-b", ServiceDate: 1000}: 1,
		{TripIdentifier: "trip-c", ServiceDate: 1000}: 1,
	}
	err = repo.ExportWindowSnapshot(ctx, regionID, open, func(c map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
		page, pageErr := nextPage(0, 10)
		if pageErr != nil {
			return pageErr
		}
		if got := ghostBusIDs(page); !reflect.DeepEqual(got, wantOpenIDs) {
			return fmt.Errorf("page ids = %v, want %v", got, wantOpenIDs)
		}
		if !reflect.DeepEqual(c, wantOpenCounts) {
			return fmt.Errorf("counts = %v, want %v", c, wantOpenCounts)
		}
		return nil
	})
	if err != nil {
		t.Errorf("ExportWindowSnapshot(no Before): %v", err)
	}
}

func ghostBusIDs(reports []ghostbus.Report) []int64 {
	out := make([]int64, 0, len(reports))
	for _, r := range reports {
		out = append(out, r.ID)
	}
	return out
}
