package httpapi

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
)

func TestAdminGhostBusFiltersApplyToPagesAndCSVCounts(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	const path = "/api/admin/v1/regions/1/ghost_bus_reports"
	seed := func(region int64, label, route, stop string, at time.Time) {
		t.Helper()
		f.seedReportWith(t, region, label, at, func(in *ghostbus.NewReport) {
			in.TripIdentifier = "same-trip"
			in.ServiceDate = testNow.UnixMilli()
			in.RouteIdentifier = route
			in.StopIdentifier = stop
		})
	}
	seed(regionPuget, "other-route", "1_2", "stop-a", testNow)
	seed(regionPuget, "other-stop", "1_1", "stop-b", testNow)
	seed(regionPuget, "first", "1_1", "stop-a", testNow)
	seed(regionPuget, "expired-window", "1_1", "stop-a", testNow.Add(-time.Second))
	seed(regionTampa, "other-region", "1_1", "stop-a", testNow)
	seed(regionPuget, "second", "1_1", "stop-a", testNow.Add(time.Second))
	parameters := "?route_id=1_1&stop_id=stop-a&since=" + url.QueryEscape(testNow.Format(time.RFC3339))

	first := f.do(http.MethodGet, path+parameters+"&limit=1", "")
	got := array(t, first, http.StatusOK)
	if len(got) != 1 || str(t, got[0], "public_identifier") != "tok_first" {
		t.Errorf("first matching page = %v", got)
	}
	cursor := first.Header().Get("X-Sidecar-Next-Cursor")
	if cursor == "" {
		t.Fatal("second matching report did not produce a cursor")
	}
	next := f.do(http.MethodGet, path+parameters+"&limit=1&cursor="+url.QueryEscape(cursor), "")
	got = array(t, next, http.StatusOK)
	if len(got) != 1 || str(t, got[0], "public_identifier") != "tok_second" || next.Header().Get("X-Sidecar-Next-Cursor") != "" {
		t.Errorf("last matching page = %v", got)
	}

	rec := f.do(http.MethodGet, path+".csv"+parameters, "")
	lines, err := csv.NewReader(rec.Body).ReadAll()
	if rec.Code != http.StatusOK || err != nil || len(lines) != 3 {
		t.Fatalf("filtered CSV returned status %d, rows %d, parse error %v", rec.Code, len(lines), err)
	}
	countCol := slices.Index(lines[0], "trip_report_count")
	if countCol < 0 {
		t.Fatalf("filtered CSV header %v has no count column", lines[0])
	}
	for i, want := range []string{"tok_first", "tok_second"} {
		if row := lines[i+1]; row[0] != want || row[countCol] != "2" {
			t.Errorf("filtered CSV row %d has id %q and count %q, want id %q and count 2", i, row[0], row[countCol], want)
		}
	}

	ranked := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_trip_counts"+parameters, ""), http.StatusOK)
	if len(ranked) != 1 || ranked[0]["trip_identifier"] != "same-trip" || ranked[0]["report_count"] != float64(2) {
		t.Errorf("filtered trip ranking = %v, want same-trip with 2 reports", ranked)
	}

	for _, name := range []string{"route_id", "stop_id"} {
		duplicate := fmt.Sprintf("?%s=a&%s=b", name, name)
		if code := f.do(http.MethodGet, path+duplicate, "").Code; code != http.StatusBadRequest {
			t.Errorf("duplicate %s returned status %d, want 400", name, code)
		}
	}
}
