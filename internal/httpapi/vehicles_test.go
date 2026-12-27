package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/cache"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
	"github.com/OneBusAway/sidecar/internal/vehicles"
	"github.com/OneBusAway/sidecar/internal/weather"
)

// fakeOBA is an obaapi.Client that returns a canned fleet or a canned error.
// calls is atomic because the fetch it counts runs on cache.Get's detached
// context, in its own goroutine, independent of whichever goroutine is
// reading calls from a test assertion.
type fakeOBA struct {
	fleet []obaapi.Vehicle
	err   error
	calls atomic.Int64
}

func (f *fakeOBA) Fleet(context.Context, regions.Region) ([]obaapi.Vehicle, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return f.fleet, nil
}

// ArrivalAndDeparture is unused by these tests; it exists only so fakeOBA
// still satisfies obaapi.Client.
func (f *fakeOBA) ArrivalAndDeparture(context.Context, regions.Region, obaapi.DepartureQuery) (obaapi.Departure, error) {
	return obaapi.Departure{}, nil
}

// TripDetails is unused by these tests; it exists only so fakeOBA still
// satisfies obaapi.Client.
func (f *fakeOBA) TripDetails(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
	return nil, nil
}

// ArrivalsAndDeparturesForStop is unused by these tests; it exists only so
// fakeOBA still satisfies obaapi.Client.
func (f *fakeOBA) ArrivalsAndDeparturesForStop(context.Context, regions.Region, obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
	return nil, nil
}

// newTestRegions opens a migrated store and seeds it with the given regions.
// There is no shared helper for this in the package -- the existing tests each
// call sqlitetest.Open and seed inline -- so this one is defined here and
// reused by both the vehicles and weather handler tests.
func newTestRegions(t *testing.T, regs ...regions.Region) regions.Repository {
	t.Helper()
	store := sqlitetest.Open(t)
	if err := store.Regions().UpsertFromDirectory(context.Background(), regs, testNow); err != nil {
		t.Fatalf("seed regions: %v", err)
	}
	// UpsertFromDirectory deliberately ignores the locally-managed columns, so
	// any region needing one of them gets it through SetLocalFields. Gated on
	// all three fields, not just OBAAPIKey: a caller seeding only Timezone or
	// DefaultAgencyID (the weather tests, in particular) must not have
	// it silently dropped.
	for _, r := range regs {
		if r.DefaultAgencyID == "" && r.Timezone == "" && r.OBAAPIKey == "" {
			continue
		}
		if err := store.Regions().SetLocalFields(context.Background(), r.ID, regions.LocalFields{
			DefaultAgencyID: r.DefaultAgencyID, Timezone: r.Timezone, OBAAPIKey: r.OBAAPIKey,
		}, testNow); err != nil {
			t.Fatalf("set key for region %d: %v", r.ID, err)
		}
	}
	return store.Regions()
}

func newVehiclesTestServer(t *testing.T, oba obaapi.Client, regs regions.Repository) http.Handler {
	t.Helper()
	return newVehiclesTestServerWithLogger(t, oba, regs, discardLogger())
}

// newVehiclesTestServerWithLogger is newVehiclesTestServer with the router's
// logger supplied, for tests that assert on what gets logged.
func newVehiclesTestServerWithLogger(t *testing.T, oba obaapi.Client, regs regions.Repository, logger *slog.Logger) http.Handler {
	t.Helper()
	now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	svc := vehicles.NewService(oba,
		cache.New[vehicles.FleetSnapshot](30*time.Minute, 8, 12*time.Second, now),
		cache.New[[]vehicles.Match](5*time.Minute, 64, 13*time.Second, now),
		discardLogger(),
	)
	return NewRouter(Deps{
		Regions:  regs,
		Vehicles: svc,
		Now:      now,
		Logger:   logger,
	})
}

func TestVehiclesUnknownRegionIs404(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	srv := newVehiclesTestServer(t, &fakeOBA{}, regs)

	for _, seg := range []string{"99", "nope", "99999999999999999999999"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/"+seg+"/vehicles?query=abc", nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("segment %q: status = %d, want 404", seg, rec.Code)
		}
		if got := rec.Body.String(); got != notFoundBody {
			t.Errorf("segment %q: body = %q, want %q", seg, got, notFoundBody)
		}
		// writeRegionNotFound is shared with the alerts handler; pin the
		// header here so a future edit to the shared helper (e.g. dropping
		// this line) fails a test instead of shipping a 404 with no
		// Content-Type.
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("segment %q: Content-Type = %q, want application/json", seg, got)
		}
	}
}

func TestVehiclesShortQueryReturnsEmptyArrayWithoutUpstream(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	oba := &fakeOBA{fleet: []obaapi.Vehicle{{AgencyID: "1", AgencyName: "M", VehicleID: "1_4361"}}}
	srv := newVehiclesTestServer(t, oba, regs)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=ab", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "[]\n" && got != "[]" {
		t.Errorf("body = %q, want an empty JSON array", got)
	}
	if got := oba.calls.Load(); got != 0 {
		t.Errorf("made %d upstream calls, want 0", got)
	}
}

// A no-match search must serialize as [] and never as null: the schema says
// array, and a client decoding into an array chokes on null.
func TestVehiclesNoMatchIsEmptyArrayNotNull(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	srv := newVehiclesTestServer(t, &fakeOBA{fleet: []obaapi.Vehicle{
		{AgencyID: "1", AgencyName: "M", VehicleID: "1_4361"},
	}}, regs)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=zzz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got == "null\n" || got == "null" {
		t.Fatal("body = null, want []")
	}
	var out []vehicles.Match
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != 0 {
		t.Errorf("got %d matches, want 0", len(out))
	}
}

func TestVehiclesSuccessShape(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	srv := newVehiclesTestServer(t, &fakeOBA{fleet: []obaapi.Vehicle{
		{AgencyID: "1", AgencyName: "Metro Transit", VehicleID: "1_4361"},
	}}, regs)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	// The JSON key set is the wire contract. Compare against a literal rather
	// than a golden file; these names come from openapi.yaml's VehicleMatch
	// schema (required: id, name, vehicle_id).
	var raw []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(raw) != 1 {
		t.Fatalf("got %d matches, want 1", len(raw))
	}
	wantKeys := map[string]bool{"id": true, "name": true, "vehicle_id": true}
	for k := range raw[0] {
		if !wantKeys[k] {
			t.Errorf("unexpected JSON key %q", k)
		}
		delete(wantKeys, k)
	}
	for k := range wantKeys {
		t.Errorf("missing JSON key %q", k)
	}
}

func TestVehiclesAgencyFilterRunsBeforeCap(t *testing.T) {
	t.Parallel()
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	const agency = "Rapid+Transit_1"
	fleet := make([]obaapi.Vehicle, 0, vehicles.MaxResults+1)
	for i := range vehicles.MaxResults {
		fleet = append(fleet, obaapi.Vehicle{
			AgencyID: "Metro", AgencyName: "Metro", VehicleID: fmt.Sprintf("Metro_999_%03d", i),
		})
	}
	fleet = append(fleet, obaapi.Vehicle{AgencyID: agency, AgencyName: "Rapid Transit", VehicleID: "Rapid_999_bus"})
	oba := &fakeOBA{fleet: fleet}
	server := newVehiclesTestServer(t, oba, regs)
	search := func(agencyID string) []vehicles.Match {
		t.Helper()
		query := url.Values{"query": {"999"}, "agency_id": {agencyID}}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/regions/1/vehicles?"+query.Encode(), nil)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", query.Encode(), rec.Code)
		}
		var out []vehicles.Match
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := search(""); len(got) != vehicles.MaxResults || got[0].ID != "Metro" {
		t.Fatalf("unfiltered results = %d, want %d Metro vehicles", len(got), vehicles.MaxResults)
	}
	if got := search(agency); len(got) != 1 || got[0].ID != agency || got[0].VehicleID != "Rapid_999_bus" {
		t.Errorf("filtered results = %d, want the one matching Rapid Transit vehicle", len(got))
	}
	if got := search(strings.ToLower(agency)); got == nil || len(got) != 0 {
		t.Errorf("different-case agency ID returned %d results, want an empty array", len(got))
	}
	if got := search(""); len(got) != vehicles.MaxResults {
		t.Errorf("agency filter changed the cached regional search: %d results", len(got))
	}
	if got := oba.calls.Load(); got != 1 {
		t.Errorf("vehicle searches made %d fleet requests, want a shared cache hit", got)
	}
}

func TestVehiclesUpstreamFailureIs502(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	srv := newVehiclesTestServer(t, &fakeOBA{err: errors.New("upstream down")}, regs)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))

	// 200 [] would be indistinguishable from "no such bus", telling a rider
	// their existing bus does not exist.
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

func TestVehiclesUnconfiguredKeyIs502(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", Active: true})
	srv := newVehiclesTestServer(t, &fakeOBA{err: obaapi.ErrNotConfigured}, regs)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

// erroringRegions is a regions.Repository whose Get always fails with a
// non-ErrNotFound error, covering the one branch in vehiclesHandler.search
// (and alertsHandler.buildFeed) that the ErrNotFound-only fixtures above
// never reach: a real store failure, which must become a 500 with an empty
// body, not a 404 and not anything that leaks the underlying error to the
// rider.
type erroringRegions struct{ err error }

func (e erroringRegions) Get(context.Context, int64) (regions.Region, error) {
	return regions.Region{}, e.err
}
func (e erroringRegions) List(context.Context) ([]regions.Region, error) { return nil, e.err }
func (e erroringRegions) UpsertFromDirectory(context.Context, []regions.Region, time.Time) error {
	return e.err
}
func (e erroringRegions) SetLocalFields(context.Context, int64, regions.LocalFields, time.Time) error {
	return e.err
}
func (e erroringRegions) PatchLocalFields(context.Context, int64, regions.LocalFieldPatch, time.Time) (regions.Region, error) {
	return regions.Region{}, e.err
}

func TestVehiclesRegionLookupFailureIs500(t *testing.T) {
	srv := newVehiclesTestServer(t, &fakeOBA{}, erroringRegions{err: errors.New("db exploded")})

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	// Store errors are for the operator's log, never the rider's screen.
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rec.Body.String())
	}
}

// TestVehiclesLogsCancellationAtWarnOnly exercises the errreport.CancelLevel choice
// through the actual handler and a capturing slog.Handler, rather than
// calling it directly: the earlier version of this test suite had zero
// coverage of it at all, so replacing its body with an unconditional
// "return slog.LevelError" survived every other test in the package.
func TestVehiclesLogsCancellationAtWarnOnly(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    string // level slog.TextHandler prints, e.g. "level=WARN"
		wantNot string
	}{
		{
			name: "a client disconnecting mid-search (context.Canceled) logs at Warn",
			err:  context.Canceled, want: "level=WARN", wantNot: "level=ERROR",
		},
		{
			// The detached fetch's own budget elapsing, or obaapi's
			// per-attempt timeout: the upstream is slow or down, which is
			// exactly what should page, not get demoted.
			name: "a fetch-budget timeout (context.DeadlineExceeded) logs at Error",
			err:  context.DeadlineExceeded, want: "level=ERROR", wantNot: "level=WARN",
		},
		{
			name: "a plain upstream error logs at Error",
			err:  errors.New("upstream exploded"), want: "level=ERROR", wantNot: "level=WARN",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A real sentinel key on the region, not the placeholder "k" used
			// elsewhere in this file: the design spec's key-in-logs test
			// requires asserting a real key never reaches the log, and "k" is
			// indistinguishable from any other short log token. This is also
			// what catches a handler edit that logs the whole regions.Region
			// (e.g. "region", region) instead of picking region_id -- without
			// regions.Region.LogValue omitting OBAAPIKey, that substitution
			// would print the key here in full.
			regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: sentinelKey, Active: true})
			now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
			var buf bytes.Buffer
			capturingLogger := slog.New(slog.NewTextHandler(&buf, nil))

			svc := vehicles.NewService(&fakeOBA{err: tt.err},
				cache.New[vehicles.FleetSnapshot](30*time.Minute, 8, 12*time.Second, now),
				cache.New[[]vehicles.Match](5*time.Minute, 64, 13*time.Second, now),
				discardLogger(),
			)
			srv := NewRouter(Deps{Regions: regs, Vehicles: svc, Now: now, Logger: capturingLogger})

			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))

			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", rec.Code)
			}
			assertLevel(t, buf.String(), tt.want, tt.wantNot)
			if got := buf.String(); strings.Contains(got, sentinelKey) {
				t.Errorf("log output leaks the region's API key: %s", got)
			}
		})
	}
}

// TestVehiclesUpstreamOutageIsFetchedAndReportedOnce is the regression test
// for Sentry SIDECAR-6: with the upstream down, every keystroke re-dialled it
// and logged another Error. With the fleet cache remembering failures, the
// first search fetches and logs at Error; the ones after it, inside the
// failure TTL, are still 502 but make no upstream call and log at Warn. Once
// the TTL passes the upstream is tried again. Weather shares the level rule
// (upstreamLogLevel); TestWeatherReplayedFailureLogsAtWarn covers its wiring.
func TestVehiclesUpstreamOutageIsFetchedAndReportedOnce(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	var clock atomic.Int64 // seconds past the base instant
	now := func() time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(clock.Load()) * time.Second)
	}
	var buf bytes.Buffer
	oba := &fakeOBA{err: errors.New("dial tcp: connection refused")}
	svc := vehicles.NewService(oba,
		cache.New[vehicles.FleetSnapshot](30*time.Minute, 8, 12*time.Second, now).RememberFailures(30*time.Second),
		cache.New[[]vehicles.Match](5*time.Minute, 64, 13*time.Second, now),
		discardLogger(),
	)
	srv := NewRouter(Deps{Regions: regs, Vehicles: svc, Now: now, Logger: slog.New(slog.NewTextHandler(&buf, nil))})

	search := func(query string) string {
		t.Helper()
		buf.Reset()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query="+query, nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("query %q: status = %d, want 502", query, rec.Code)
		}
		return buf.String()
	}

	assertLevel(t, search("436"), "level=ERROR", "level=WARN")

	// The next keystrokes, and a repeat of the first query, all land inside
	// the failure TTL.
	clock.Store(29)
	for _, q := range []string{"4361", "43612", "436"} {
		assertLevel(t, search(q), "level=WARN", "level=ERROR")
	}
	if got := oba.calls.Load(); got != 1 {
		t.Fatalf("upstream fetched %d times during the failure TTL, want 1", got)
	}

	clock.Store(30)
	assertLevel(t, search("436"), "level=ERROR", "level=WARN")
	if got := oba.calls.Load(); got != 2 {
		t.Errorf("upstream fetched %d times after the failure TTL, want 2", got)
	}
}

// sentinelKey is a real-looking API key seeded onto the region in the log
// tests above and in weather_test.go's TestWeatherLogsCancellationAtWarnOnly,
// so those tests can assert it never reaches the captured log output -- the
// direct half of the design spec's key-in-logs requirement (the durable half
// is regions.Region.LogValue, in internal/regions/region.go).
const sentinelKey = "SENTINEL-REGION-OBA-API-KEY-do-not-log"

func TestNewRouter_VehiclesAndWeatherRequireRegions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		deps Deps
	}{
		{"vehicles", Deps{Vehicles: &vehicles.Service{}, Logger: discardLogger()}},
		{"weather", Deps{Weather: &weather.Service{}, Logger: discardLogger()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				msg, ok := recover().(string)
				if !ok {
					t.Fatal("NewRouter did not panic with a message when Deps.Regions is nil")
				}
				assertContains(t, "panic message", msg, "Deps.Regions")
			}()
			NewRouter(tt.deps)
		})
	}
}

// Rails serves vehicles with a ".json" suffix too (format defaults to json),
// and its redirect preserves the full path.
func TestVehiclesJSONAliasMatchesBare(t *testing.T) {
	regs := newTestRegions(t, regions.Region{ID: 1, Name: "R", OBABaseURL: "https://x/", OBAAPIKey: "k", Active: true})
	srv := newVehiclesTestServer(t, &fakeOBA{fleet: []obaapi.Vehicle{
		{AgencyID: "1", AgencyName: "Metro Transit", VehicleID: "1_4361"},
	}}, regs)

	for _, q := range []string{"?query=436", "?query=4"} {
		get := func(path string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil))
			return rec
		}
		bare := get("/api/v1/regions/1/vehicles" + q)
		alias := get("/api/v1/regions/1/vehicles.json" + q)
		if bare.Code != http.StatusOK || alias.Code != bare.Code {
			t.Fatalf("%s: status bare=%d alias=%d, want 200", q, bare.Code, alias.Code)
		}
		if bare.Body.String() != alias.Body.String() {
			t.Errorf("%s: alias body differs from bare", q)
		}
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/99/vehicles.json?query=436", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown region alias status = %d, want 404", rec.Code)
	}
}
