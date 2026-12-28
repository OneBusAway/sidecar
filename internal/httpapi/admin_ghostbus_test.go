package httpapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
)

func gbInt64Ptr(v int64) *int64 { return &v }

// ghostBusListJSONFields and ghostBusDetailJSONFields are the exact field
// sets TestAdminGhostBus_JSONShape pins. They are separate slices, not one
// shared list, even though the list and detail routes happen to render the
// same shape today: asserting each independently means a future divergence
// between the two views is caught on whichever side actually changed,
// rather than by editing one list and having it silently cover both.
//
// public_identifier and the four epoch-millisecond fields (service_date,
// scheduled_arrival_at, predicted_arrival_at, prediction_last_updated_at)
// matter most here: this endpoint is unreleased and OBACloud (design spec
// section 7) will bind to these names, so a typo'd or reverted JSON tag on
// any of them has to fail a test, not just compile clean.
var ghostBusListJSONFields = []string{
	"id", "region_id", "public_identifier", "user_identifier", "trip_identifier",
	"service_date", "route_identifier", "stop_identifier", "vehicle_identifier",
	"stop_sequence", "predicted", "schedule_deviation_minutes", "wait_duration_minutes",
	"comment", "user_latitude", "user_longitude",
	"scheduled_arrival_at", "predicted_arrival_at", "prediction_last_updated_at",
	"snapshot_status", "snapshot_json", "snapshot_captured_at", "snapshot_attempts",
	"created_at",
}

var ghostBusDetailJSONFields = []string{
	"id", "region_id", "public_identifier", "user_identifier", "trip_identifier",
	"service_date", "route_identifier", "stop_identifier", "vehicle_identifier",
	"stop_sequence", "predicted", "schedule_deviation_minutes", "wait_duration_minutes",
	"comment", "user_latitude", "user_longitude",
	"scheduled_arrival_at", "predicted_arrival_at", "prediction_last_updated_at",
	"snapshot_status", "snapshot_json", "snapshot_captured_at", "snapshot_attempts",
	"created_at",
}

// seedReport creates a ghost bus report directly through the repository,
// not the rider POST route: that route's CreatedAt is always h.deps.Now(),
// and these tests need reports at controlled instants (for ?since) and with
// controlled fields (for the epoch-millisecond and snapshot tests). label
// becomes the report's trip identifier and part of its public id, so each
// call names a distinct trip within a region.
func (f *adminFixture) seedReport(t *testing.T, regionID int64, label string, createdAt time.Time) ghostbus.Report {
	t.Helper()
	return f.seedReportWith(t, regionID, label, createdAt, func(*ghostbus.NewReport) {})
}

// seedReportWith is seedReport with a hook to set fields beyond the
// minimum: the epoch-millisecond fields, the comment, and so on.
func (f *adminFixture) seedReportWith(
	t *testing.T, regionID int64, label string, createdAt time.Time, mutate func(*ghostbus.NewReport),
) ghostbus.Report {
	t.Helper()
	in := ghostbus.NewReport{
		RegionID:            regionID,
		PublicID:            "tok_" + label,
		UserIdentifier:      "user-" + label,
		TripIdentifier:      "trip-" + label,
		ServiceDate:         createdAt.UnixMilli(),
		WaitDurationMinutes: 15,
	}
	mutate(&in)
	rep, err := f.store.GhostBus().Create(context.Background(), in, createdAt)
	if err != nil {
		t.Fatalf("seed ghost bus report %q: %v", label, err)
	}
	return rep
}

// TestAdminGhostBus_ListAndSince. `since` is optional (absent means all) and
// must carry an explicit UTC offset; a naive datetime is a 400, never
// interpreted in server-local time.
func TestAdminGhostBus_ListAndSince(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	f.seedReport(t, regionPuget, "old", testNow.Add(-48*time.Hour))
	f.seedReport(t, regionPuget, "new", testNow)
	f.seedReport(t, regionTampa, "other-region", testNow)

	all := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports", ""), http.StatusOK)
	if len(all) != 2 {
		t.Fatalf("got %d reports, want 2 (region 0's must not appear)", len(all))
	}
	since := testNow.Add(-48*time.Hour + time.Millisecond).UTC().Format(time.RFC3339Nano)
	recent := array(t, f.do(http.MethodGet,
		"/api/admin/v1/regions/1/ghost_bus_reports?since="+url.QueryEscape(since), ""), http.StatusOK)
	if len(recent) != 1 {
		t.Errorf("got %d reports since %s, want 1", len(recent), since)
	}
	atFirst := testNow.Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	exact := array(t, f.do(http.MethodGet,
		"/api/admin/v1/regions/1/ghost_bus_reports?since="+url.QueryEscape(atFirst), ""), http.StatusOK)
	if len(exact) != 2 {
		t.Errorf("got %d reports at or after first report timestamp, want 2", len(exact))
	}
	for _, bad := range []string{"2026-08-27T00:00:00", "yesterday", "1756252800"} {
		if rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports?since="+url.QueryEscape(bad), ""); rec.Code != http.StatusBadRequest {
			t.Errorf("since=%q: status = %d, want 400", bad, rec.Code)
		}
	}
}

func TestAdminGhostBus_TripCounts(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	today := testNow.UnixMilli()
	tomorrow := testNow.Add(24 * time.Hour).UnixMilli()
	seed := func(region int64, label, trip string, serviceDate int64, createdAt time.Time) {
		f.seedReportWith(t, region, label, createdAt, func(r *ghostbus.NewReport) {
			r.TripIdentifier, r.ServiceDate = trip, serviceDate
		})
	}
	seed(regionPuget, "first", "repeat", today, testNow)
	seed(regionPuget, "second", "repeat", today, testNow)
	seed(regionPuget, "other-date", "repeat", tomorrow, testNow)
	seed(regionPuget, "single", "single", today, testNow)
	seed(regionPuget, "old", "repeat", today, testNow.Add(-2*time.Hour))
	seed(regionTampa, "foreign", "repeat", today, testNow)

	path := "/api/admin/v1/regions/1/ghost_bus_trip_counts?since=" +
		url.QueryEscape(testNow.Add(-time.Hour).Format(time.RFC3339))
	response := f.do(http.MethodGet, path+"&limit=1", "")
	rows := array(t, response, http.StatusOK)
	if len(rows) != 1 || rows[0]["trip_identifier"] != "repeat" ||
		num(t, rows[0], "service_date") != float64(today) || num(t, rows[0], "report_count") != 2 {
		t.Fatalf("top trip = %v, want repeat for today with 2 reports", rows)
	}
	if total := totalCount(t, response.Header()); total != 3 {
		t.Errorf("total trip instances = %d, want 3", total)
	}
	next := array(t, f.do(http.MethodGet, path+"&limit=2&offset=1", ""), http.StatusOK)
	if len(next) != 2 || next[0]["trip_identifier"] != "repeat" ||
		num(t, next[0], "service_date") != float64(tomorrow) || next[1]["trip_identifier"] != "single" {
		t.Errorf("remaining trips = %v, want tomorrow's repeat and today's single", next)
	}
}

// TestAdminGhostBus_JSONShape pins the exact field set of both the list
// item and the detail response (see the field-list vars above for why they
// are asserted separately). It also pins that public_identifier round-trips
// as the report's actual public id, catching a tag that compiles but names
// the wrong field.
func TestAdminGhostBus_JSONShape(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	rep := f.seedReport(t, regionPuget, "shape", testNow)

	list := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports", ""), http.StatusOK)
	if len(list) != 1 {
		t.Fatalf("got %d reports, want 1", len(list))
	}
	assertKeys(t, "listed ghost bus report", list[0], ghostBusListJSONFields)
	if v := str(t, list[0], "public_identifier"); v != rep.PublicID {
		t.Errorf("public_identifier = %q, want %q", v, rep.PublicID)
	}

	got := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports/"+rep.PublicID, ""), http.StatusOK)
	assertKeys(t, "ghost bus report detail", got, ghostBusDetailJSONFields)
	if v := str(t, got, "public_identifier"); v != rep.PublicID {
		t.Errorf("public_identifier = %q, want %q", v, rep.PublicID)
	}
}

// TestAdminGhostBus_EpochMillisecondFieldsPassThrough. service_date and the
// three arrival timestamps are OBA identifiers and dedupe keys, not
// instants: they cross the wire as the integers they arrived as, and
// reformatting one as RFC 3339 would break the dedupe key (design spec
// section 5).
func TestAdminGhostBus_EpochMillisecondFieldsPassThrough(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	const (
		serviceDate           = int64(1754809200000)
		scheduledArrivalAt    = int64(1754812800123)
		predictedArrivalAt    = int64(1754812845456)
		predictionLastUpdated = int64(1754812700789)
	)
	rep := f.seedReportWith(t, regionPuget, "epoch", testNow, func(in *ghostbus.NewReport) {
		in.ServiceDate = serviceDate
		in.ScheduledArrivalAt = gbInt64Ptr(scheduledArrivalAt)
		in.PredictedArrivalAt = gbInt64Ptr(predictedArrivalAt)
		in.PredictionLastUpdatedAt = gbInt64Ptr(predictionLastUpdated)
	})

	want := map[string]int64{
		"service_date":               serviceDate,
		"scheduled_arrival_at":       scheduledArrivalAt,
		"predicted_arrival_at":       predictedArrivalAt,
		"prediction_last_updated_at": predictionLastUpdated,
	}

	checkFields := func(t *testing.T, got map[string]any) {
		t.Helper()
		for field, wantVal := range want {
			// num() asserts the JSON value decodes as a float64; a handler
			// that mistakenly ran one of these through formatInstant would
			// emit a JSON string here instead, and this assertion would
			// fail with a type error rather than a value mismatch.
			if gotVal := int64(num(t, got, field)); gotVal != wantVal {
				t.Errorf("%s = %v, want the integer %d unchanged", field, got[field], wantVal)
			}
		}
	}

	t.Run("list", func(t *testing.T) {
		list := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports", ""), http.StatusOK)
		if len(list) != 1 {
			t.Fatalf("got %d reports, want 1", len(list))
		}
		checkFields(t, list[0])
	})

	t.Run("detail", func(t *testing.T) {
		got := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports/"+rep.PublicID, ""), http.StatusOK)
		checkFields(t, got)
	})
}

// TestAdminGhostBus_DetailCarriesTheRawSnapshot.
func TestAdminGhostBus_DetailCarriesTheRawSnapshot(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	const snapshotDoc = `{"status":{"phase":"in_progress","lastKnownLocation":{"lat":47.61,"lon":-122.34}},"display":{"route_short_name":"44"}}`
	rep := f.seedReportWith(t, regionPuget, "snap", testNow, func(*ghostbus.NewReport) {})
	if err := f.store.GhostBus().MarkSnapshotCaptured(context.Background(), rep.ID, snapshotDoc, testNow); err != nil {
		t.Fatalf("mark captured: %v", err)
	}

	got := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports/"+rep.PublicID, ""), http.StatusOK)
	if v := str(t, got, "snapshot_status"); v != ghostbus.SnapshotCaptured {
		t.Errorf("snapshot_status = %q, want %q", v, ghostbus.SnapshotCaptured)
	}

	gotSnap, ok := got["snapshot_json"].(map[string]any)
	if !ok {
		t.Fatalf("snapshot_json = %v (%T), want a decoded object", got["snapshot_json"], got["snapshot_json"])
	}
	var wantSnap map[string]any
	if err := json.Unmarshal([]byte(snapshotDoc), &wantSnap); err != nil {
		t.Fatalf("decode want snapshot: %v", err)
	}
	if !reflect.DeepEqual(gotSnap, wantSnap) {
		t.Errorf("snapshot_json = %#v, want exactly the captured document %#v", gotSnap, wantSnap)
	}

	// A report in another region is 404: the region path segment is a
	// fence, not a filter, and GetByPublicID's own region_id condition is
	// what makes that true here.
	if rec := f.do(http.MethodGet, "/api/admin/v1/regions/0/ghost_bus_reports/"+rep.PublicID, ""); rec.Code != http.StatusNotFound {
		t.Errorf("foreign region: status = %d, want 404; body = %s", rec.Code, rec.Body.String())
	}

	// A pending report (no captured snapshot yet) must answer null, not an
	// empty object or an error.
	pending := f.seedReport(t, regionPuget, "pending", testNow)
	gotPending := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports/"+pending.PublicID, ""), http.StatusOK)
	if gotPending["snapshot_json"] != nil {
		t.Errorf("pending report snapshot_json = %v, want null", gotPending["snapshot_json"])
	}
}

// TestAdminGhostBus_CSVContract mirrors the survey CSV contract.
func TestAdminGhostBus_CSVContract(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	f.seedReportWith(t, regionPuget, "csv", testNow, func(in *ghostbus.NewReport) {
		in.Comment = "=cmd|' /C calc'!A0"
	})

	rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports.csv", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	for header, want := range map[string]string{
		"Content-Type":           "text/csv",
		"X-Content-Type-Options": "nosniff",
		"Cache-Control":          "no-store",
		"Content-Disposition":    `attachment; filename="ghost-bus-reports-1.csv"`,
	} {
		if got := rec.Header().Get(header); !strings.HasPrefix(got, want) {
			t.Errorf("%s = %q, want a value starting with %q", header, got, want)
		}
	}
	// The guarded cell has no comma, quote, or newline of its own, so
	// encoding/csv leaves it unquoted -- the literal apostrophe-prefixed
	// text appears verbatim in the body, with no wrapping double quote to
	// look for.
	if !strings.Contains(rec.Body.String(), "'=cmd") {
		t.Errorf("rider comment not defused:\n%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "\n=cmd") || strings.Contains(rec.Body.String(), ",=cmd") {
		t.Errorf("rider comment reached the export unguarded:\n%s", rec.Body.String())
	}
}

func TestAdminGhostBus_ClosedExportWindow(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)

	for i, offset := range []time.Duration{-time.Second, 0, time.Second, 2 * time.Second} {
		f.seedReportWith(t, regionPuget, string(rune('a'+i)), testNow.Add(offset), func(in *ghostbus.NewReport) {
			in.TripIdentifier = "same-trip"
			in.ServiceDate = testNow.UnixMilli()
		})
	}
	f.seedReport(t, regionTampa, "foreign", testNow)
	const path = "/api/admin/v1/regions/1/ghost_bus_reports"
	bound := func(t time.Time) string { return url.QueryEscape(t.Format(time.RFC3339Nano)) }
	parameters := "?since=" + bound(testNow) + "&before=" + bound(testNow.Add(time.Second))
	got := array(t, f.do(http.MethodGet, path+parameters, ""), http.StatusOK)
	if len(got) != 1 || str(t, got[0], "public_identifier") != "tok_b" {
		t.Fatalf("closed window contains the wrong reports: %v", got)
	}

	rec := f.do(http.MethodGet, path+".csv"+parameters, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d, body = %s", rec.Code, rec.Body)
	}
	lines, err := csv.NewReader(rec.Body).ReadAll()
	if err != nil || len(lines) != 2 {
		t.Fatalf("CSV rows = %v, error = %v", lines, err)
	}
	col := slices.Index(lines[0], "trip_report_count")
	if col < 0 || lines[1][col] != "1" {
		t.Fatalf("CSV trip count must use the same window: %v", lines[1])
	}
	const ranking = "/api/admin/v1/regions/1/ghost_bus_trip_counts"
	ranked := f.do(http.MethodGet, ranking+parameters, "")
	counts := array(t, ranked, http.StatusOK)
	if len(counts) != 1 || counts[0]["trip_identifier"] != "same-trip" || num(t, counts[0], "report_count") != 1 {
		t.Fatalf("rankings must use the same window as the CSV: %v", counts)
	}
	if bad := f.do(http.MethodGet, ranking+"?before=2026-12-26T12%3A00", ""); bad.Code != http.StatusBadRequest {
		t.Errorf("ranking with a naive before timestamp = %d, want 400", bad.Code)
	}
	fractional := "?before=" + bound(testNow.Add(time.Second+time.Nanosecond))
	got = array(t, f.do(http.MethodGet, path+fractional, ""), http.StatusOK)
	if len(got) != 3 {
		t.Fatalf("fractional upper bound returned %d rows, want three", len(got))
	}

	for _, invalid := range []string{"?before=2026-12-26T12%3A00", "?since=" + bound(testNow) + "&before=" + bound(testNow)} {
		if rec := f.do(http.MethodGet, path+invalid, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("invalid bounds %q returned %d", invalid, rec.Code)
		}
	}
}
