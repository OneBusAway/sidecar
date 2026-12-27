package ghostbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// snapBase is a fixed instant every test schedules against, so the
// scheduler's Now func never touches the wall clock.
var snapBase = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

const snapTestRegionID = 1

var snapTestRegion = regions.Region{ID: snapTestRegionID, Name: "Test Region", Active: true}

// --- fakes ---------------------------------------------------------------

// snapCall records one call the scheduler made against fakeSnapRepo's
// terminal methods, so tests can assert exactly which ones fired (and, just
// as importantly, which did not).
type snapCall struct {
	method       string // "captured", "unavailable", or "failure"
	id           int64
	snapshotJSON string
}

// fakeSnapRepo is a slice-backed Repository recording every terminal call.
// CheckAll is sequential (no goroutines), so no locking is needed.
type fakeSnapRepo struct {
	reports       []Report
	calls         []snapCall
	failureReturn int64
	failureErr    error
}

func (r *fakeSnapRepo) Create(context.Context, NewReport, time.Time) (Report, error) {
	panic("not used by the scheduler")
}

func (r *fakeSnapRepo) ListPendingSnapshots(_ context.Context, limit int64) ([]Report, error) {
	if int64(len(r.reports)) > limit {
		return r.reports[:limit], nil
	}
	return r.reports, nil
}

func (r *fakeSnapRepo) MarkSnapshotCaptured(_ context.Context, id int64, snapshotJSON string, _ time.Time) error {
	r.calls = append(r.calls, snapCall{method: "captured", id: id, snapshotJSON: snapshotJSON})
	return nil
}

func (r *fakeSnapRepo) MarkSnapshotUnavailable(_ context.Context, id int64, _ time.Time) error {
	r.calls = append(r.calls, snapCall{method: "unavailable", id: id})
	return nil
}

func (r *fakeSnapRepo) RecordSnapshotFailure(_ context.Context, id int64, _ time.Time) (int64, error) {
	r.calls = append(r.calls, snapCall{method: "failure", id: id})
	return r.failureReturn, r.failureErr
}

func (r *fakeSnapRepo) ListForExport(context.Context, int64, ExportWindow) ([]Report, error) {
	panic("not used by the scheduler")
}

func (r *fakeSnapRepo) ListForExportPage(context.Context, int64, ExportWindow, int64, int) ([]Report, error) {
	panic("not used by the scheduler")
}

func (r *fakeSnapRepo) TripReportCounts(context.Context, int64, ExportWindow) (map[TripKey]int, error) {
	panic("not used by the scheduler")
}

func (r *fakeSnapRepo) ListRecentPage(context.Context, int64, ExportWindow, ReportCursor, int) ([]Report, error) {
	panic("not used by the scheduler")
}
func (r *fakeSnapRepo) GetByPublicID(context.Context, int64, string) (Report, error) {
	panic("not used by the scheduler")
}

func (r *fakeSnapRepo) callsOf(method string) []snapCall {
	var out []snapCall
	for _, c := range r.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

// fakeSnapRegions is a scriptable regions.Repository; only Get is exercised
// by the scheduler, so every other method panics if the scheduler ever
// calls it.
type fakeSnapRegions struct {
	fn    func(ctx context.Context, id int64) (regions.Region, error)
	calls int
}

func (f *fakeSnapRegions) Get(ctx context.Context, id int64) (regions.Region, error) {
	f.calls++
	return f.fn(ctx, id)
}

func (f *fakeSnapRegions) List(context.Context) ([]regions.Region, error) {
	panic("not used by the scheduler")
}

func (f *fakeSnapRegions) UpsertFromDirectory(context.Context, []regions.Region, time.Time) error {
	panic("not used by the scheduler")
}

func (f *fakeSnapRegions) SetLocalFields(context.Context, int64, regions.LocalFields, time.Time) error {
	panic("not used by the scheduler")
}

func (f *fakeSnapRegions) PatchLocalFields(context.Context, int64, regions.LocalFieldPatch, time.Time) (regions.Region, error) {
	panic("not used by the scheduler")
}

// fakeTripDetailsSource implements TripDetailsSource with an injectable
// func so each test can script the upstream response, and records every
// query it was asked.
type fakeTripDetailsSource struct {
	fn      func(ctx context.Context, region regions.Region, q obaapi.TripDetailsQuery) (json.RawMessage, error)
	queries []obaapi.TripDetailsQuery
}

func (f *fakeTripDetailsSource) TripDetails(ctx context.Context, region regions.Region, q obaapi.TripDetailsQuery) (json.RawMessage, error) {
	f.queries = append(f.queries, q)
	return f.fn(ctx, region, q)
}

// --- helpers ---------------------------------------------------------------

// snapFixture builds a distinct pending Report for regionID, with every
// identity field derived from id so TestSnapshotSchedulerPassesReportIdentity
// can tell fields apart.
func snapFixture(id, regionID int64) Report {
	return Report{
		ID:              id,
		RegionID:        regionID,
		PublicID:        fmt.Sprintf("pub-%d", id),
		TripIdentifier:  fmt.Sprintf("1_trip%d", id),
		ServiceDate:     1700000000000 + id,
		RouteIdentifier: fmt.Sprintf("1_route%d", id),
		StopIdentifier:  fmt.Sprintf("1_stop%d", id),
		SnapshotStatus:  SnapshotPending,
	}
}

func testSnapLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newSnapScheduler(repo Repository, regionsRepo regions.Repository, oba TripDetailsSource) *SnapshotScheduler {
	return &SnapshotScheduler{
		Repo:    repo,
		Regions: regionsRepo,
		OBA:     oba,
		Now:     func() time.Time { return snapBase },
		Logger:  testSnapLogger(),
	}
}

func singleRegionFake() *fakeSnapRegions {
	return &fakeSnapRegions{fn: func(_ context.Context, id int64) (regions.Region, error) {
		if id != snapTestRegionID {
			return regions.Region{}, regions.ErrNotFound
		}
		return snapTestRegion, nil
	}}
}

// --- tests -------------------------------------------------------------

func TestSnapshotSchedulerCaptures(t *testing.T) {
	t.Parallel()
	rep := snapFixture(1, snapTestRegionID)
	repo := &fakeSnapRepo{reports: []Report{rep}}
	wantJSON := json.RawMessage(`{"current_time":1,"status":{"phase":"x"}}`)
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return wantJSON, nil
	}}
	s := newSnapScheduler(repo, singleRegionFake(), oba)

	s.CheckAll(context.Background())

	captured := repo.callsOf("captured")
	if len(captured) != 1 {
		t.Fatalf("captured calls = %d; want 1", len(captured))
	}
	if captured[0].id != rep.ID {
		t.Errorf("captured id = %d; want %d", captured[0].id, rep.ID)
	}
	if captured[0].snapshotJSON != string(wantJSON) {
		t.Errorf("captured JSON = %q; want %q", captured[0].snapshotJSON, string(wantJSON))
	}
	if len(repo.callsOf("failure")) != 0 {
		t.Errorf("failure calls = %d; want 0", len(repo.callsOf("failure")))
	}
	if len(repo.callsOf("unavailable")) != 0 {
		t.Errorf("unavailable calls = %d; want 0", len(repo.callsOf("unavailable")))
	}
}

func TestSnapshotSchedulerNotFoundIsUnavailable(t *testing.T) {
	t.Parallel()
	rep := snapFixture(1, snapTestRegionID)
	repo := &fakeSnapRepo{reports: []Report{rep}}
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return nil, obaapi.ErrNotFound
	}}
	s := newSnapScheduler(repo, singleRegionFake(), oba)

	s.CheckAll(context.Background())

	if len(repo.callsOf("unavailable")) != 1 {
		t.Fatalf("unavailable calls = %d; want 1", len(repo.callsOf("unavailable")))
	}
	if len(repo.callsOf("failure")) != 0 {
		t.Errorf("failure calls = %d; want 0 (a definitive miss never burns a retry)", len(repo.callsOf("failure")))
	}
}

func TestSnapshotSchedulerNoKeyIsUnavailable(t *testing.T) {
	t.Parallel()
	rep := snapFixture(1, snapTestRegionID)
	repo := &fakeSnapRepo{reports: []Report{rep}}
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return nil, obaapi.ErrNotConfigured
	}}
	s := newSnapScheduler(repo, singleRegionFake(), oba)

	s.CheckAll(context.Background())

	if len(repo.callsOf("unavailable")) != 1 {
		t.Fatalf("unavailable calls = %d; want 1", len(repo.callsOf("unavailable")))
	}
	if len(repo.callsOf("failure")) != 0 {
		t.Errorf("failure calls = %d; want 0", len(repo.callsOf("failure")))
	}
}

func TestSnapshotSchedulerTransientCountsFailure(t *testing.T) {
	t.Parallel()
	rep := snapFixture(1, snapTestRegionID)
	repo := &fakeSnapRepo{reports: []Report{rep}}
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return nil, errors.New("boom")
	}}
	s := newSnapScheduler(repo, singleRegionFake(), oba)

	s.CheckAll(context.Background())

	if len(repo.callsOf("failure")) != 1 {
		t.Fatalf("failure calls = %d; want 1", len(repo.callsOf("failure")))
	}
	if len(repo.callsOf("captured")) != 0 {
		t.Errorf("captured calls = %d; want 0", len(repo.callsOf("captured")))
	}
	if len(repo.callsOf("unavailable")) != 0 {
		t.Errorf("unavailable calls = %d; want 0 (the repository owns the cap flip, not the scheduler)", len(repo.callsOf("unavailable")))
	}
}

func TestSnapshotSchedulerRegionGoneIsUnavailable(t *testing.T) {
	t.Parallel()
	rep := snapFixture(1, snapTestRegionID)
	repo := &fakeSnapRepo{reports: []Report{rep}}
	regionsFake := &fakeSnapRegions{fn: func(context.Context, int64) (regions.Region, error) {
		return regions.Region{}, regions.ErrNotFound
	}}
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		t.Fatal("OBA must not be called when the region is gone")
		return nil, nil
	}}
	s := newSnapScheduler(repo, regionsFake, oba)

	s.CheckAll(context.Background())

	if len(repo.callsOf("unavailable")) != 1 {
		t.Fatalf("unavailable calls = %d; want 1", len(repo.callsOf("unavailable")))
	}
	if len(oba.queries) != 0 {
		t.Errorf("OBA queries = %d; want 0", len(oba.queries))
	}
}

func TestSnapshotSchedulerRegionStoreErrorSkips(t *testing.T) {
	t.Parallel()
	rep := snapFixture(1, snapTestRegionID)
	repo := &fakeSnapRepo{reports: []Report{rep}}
	regionsFake := &fakeSnapRegions{fn: func(context.Context, int64) (regions.Region, error) {
		return regions.Region{}, errors.New("db locked")
	}}
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		t.Fatal("OBA must not be called on a region store error")
		return nil, nil
	}}
	s := newSnapScheduler(repo, regionsFake, oba)

	s.CheckAll(context.Background())

	if len(repo.calls) != 0 {
		t.Fatalf("repo calls = %v; want none (a store hiccup must leave the report pending)", repo.calls)
	}
}

func TestSnapshotSchedulerRegionFetchedOncePerCycle(t *testing.T) {
	t.Parallel()
	reports := []Report{
		snapFixture(1, snapTestRegionID),
		snapFixture(2, snapTestRegionID),
		snapFixture(3, snapTestRegionID),
	}
	repo := &fakeSnapRepo{reports: reports}
	regionsFake := singleRegionFake()
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}}
	s := newSnapScheduler(repo, regionsFake, oba)

	s.CheckAll(context.Background())

	if regionsFake.calls != 1 {
		t.Errorf("region Get calls = %d; want 1 (per-cycle cache)", regionsFake.calls)
	}
	if len(repo.callsOf("captured")) != 3 {
		t.Errorf("captured calls = %d; want 3", len(repo.callsOf("captured")))
	}
}

func TestSnapshotSchedulerPassesReportIdentity(t *testing.T) {
	t.Parallel()
	rep := snapFixture(42, snapTestRegionID)
	repo := &fakeSnapRepo{reports: []Report{rep}}
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}}
	s := newSnapScheduler(repo, singleRegionFake(), oba)

	s.CheckAll(context.Background())

	if len(oba.queries) != 1 {
		t.Fatalf("OBA queries = %d; want 1", len(oba.queries))
	}
	got := oba.queries[0]
	want := obaapi.TripDetailsQuery{
		TripID:      rep.TripIdentifier,
		ServiceDate: rep.ServiceDate,
		VehicleID:   rep.VehicleIdentifier,
		RouteID:     rep.RouteIdentifier,
		StopID:      rep.StopIdentifier,
	}
	if got != want {
		t.Errorf("query = %+v; want %+v", got, want)
	}
}

type snapshotTransport func(*http.Request) (*http.Response, error)

func (f snapshotTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSnapshotSchedulerKeepsReportedVehicleIdentity(t *testing.T) {
	t.Parallel()
	const reported = "2_coach_42"
	const other = "1_coach_42"
	for _, tc := range []struct {
		name, reportVehicleID string
		upstreamIgnoresFilter bool
		wantVehicleID         string
	}{
		{name: "two vehicles on the same trip", reportVehicleID: reported, wantVehicleID: reported},
		{name: "upstream ignores vehicle filter", reportVehicleID: reported, upstreamIgnoresFilter: true},
		{name: "report does not identify a vehicle", wantVehicleID: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			report := snapFixture(42, snapTestRegionID)
			report.VehicleIdentifier = tc.reportVehicleID
			repo := &fakeSnapRepo{reports: []Report{report}}
			region := snapTestRegion
			region.OBABaseURL = "https://oba.example/"
			client := &http.Client{Transport: snapshotTransport(func(req *http.Request) (*http.Response, error) {
				filter := req.URL.Query().Get("vehicleId")
				if filter != tc.reportVehicleID {
					t.Errorf("vehicleId = %q, want %q", filter, tc.reportVehicleID)
				}
				vehicle := other
				if filter == reported && !tc.upstreamIgnoresFilter {
					vehicle = reported
				}
				body := fmt.Sprintf(`{"code":200,"currentTime":1700000000000,"data":{"entry":{"tripId":%q,
					"status":{"vehicleId":%q,"position":{"lat":47,"lon":-122}}}}}`, report.TripIdentifier, vehicle)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			logger := slog.New(slog.DiscardHandler)
			s := SnapshotScheduler{
				Repo: repo, Regions: &fakeSnapRegions{fn: func(context.Context, int64) (regions.Region, error) { return region, nil }},
				OBA: obaapi.New("test-key", client, logger), Logger: logger, Now: func() time.Time { return snapBase },
			}

			s.CheckAll(t.Context())
			captured := repo.callsOf("captured")
			if len(captured) != 1 {
				t.Fatalf("captured %d snapshots, want 1", len(captured))
			}
			var snapshot struct {
				Status map[string]any `json:"status"`
			}
			if err := json.Unmarshal([]byte(captured[0].snapshotJSON), &snapshot); err != nil {
				t.Fatal(err)
			}
			if tc.wantVehicleID == "" {
				if len(snapshot.Status) != 0 {
					t.Errorf("status = %v, want no details for a different vehicle", snapshot.Status)
				}
			} else if got := snapshot.Status["vehicleId"]; got != tc.wantVehicleID {
				t.Errorf("captured vehicle = %v, want %q", got, tc.wantVehicleID)
			}
		})
	}
}

func TestSnapshotSchedulerCancellationStopsLoopAndSkipsFailure(t *testing.T) {
	t.Parallel()
	t.Run("cancel cause stops loop without recording failure", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		sigterm := errors.New("terminated signal received")
		reports := []Report{
			snapFixture(1, snapTestRegionID),
			snapFixture(2, snapTestRegionID),
			snapFixture(3, snapTestRegionID),
		}
		repo := &fakeSnapRepo{reports: reports}
		oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
			cancel(sigterm)
			return nil, fmt.Errorf("oba: %w", sigterm)
		}}
		s := newSnapScheduler(repo, singleRegionFake(), oba)

		s.CheckAll(ctx)

		if len(oba.queries) != 1 {
			t.Errorf("OBA queries = %d; want 1 (loop must stop on cancellation)", len(oba.queries))
		}
		if len(repo.calls) != 0 {
			t.Errorf("repo calls = %+v; want none on cancellation", repo.calls)
		}
	})

	t.Run("deadline exceeded still counts failure", func(t *testing.T) {
		t.Parallel()
		rep := snapFixture(1, snapTestRegionID)
		repo := &fakeSnapRepo{reports: []Report{rep}}
		oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
			return nil, fmt.Errorf("oba: %w", context.DeadlineExceeded)
		}}
		s := newSnapScheduler(repo, singleRegionFake(), oba)

		s.CheckAll(context.Background())

		if len(repo.callsOf("failure")) != 1 {
			t.Errorf("failure calls = %d; want 1", len(repo.callsOf("failure")))
		}
	})
}

func TestCanceledContextUnrelatedLookupResultWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"ErrNotFound", obaapi.ErrNotFound},
		{"ErrNotConfigured", obaapi.ErrNotConfigured},
		{"unrelated error", errors.New("upstream broke")},
	} {
		t.Run(tc.name+" on canceled ctx skips all writes", func(t *testing.T) {
			repo := &fakeSnapRepo{reports: []Report{snapFixture(1, snapTestRegionID)}}
			ctx, cancel := context.WithCancel(context.Background())
			oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
				cancel()
				return nil, tc.err
			}}
			s := newSnapScheduler(repo, singleRegionFake(), oba)

			s.CheckAll(ctx)

			if len(repo.calls) != 0 {
				t.Errorf("repo calls = %+v, want none on canceled ctx", repo.calls)
			}
		})
	}

	t.Run("successful lookup on canceled ctx skips MarkSnapshotCaptured", func(t *testing.T) {
		repo := &fakeSnapRepo{reports: []Report{snapFixture(1, snapTestRegionID)}}
		ctx, cancel := context.WithCancel(context.Background())
		oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
			cancel()
			return json.RawMessage(`{}`), nil
		}}
		s := newSnapScheduler(repo, singleRegionFake(), oba)

		s.CheckAll(ctx)

		if len(repo.calls) != 0 {
			t.Errorf("repo calls = %+v, want none after cancellation", repo.calls)
		}
	})

	t.Run("expired sweep deadline skips MarkSnapshotUnavailable on ErrNotFound", func(t *testing.T) {
		repo := &fakeSnapRepo{reports: []Report{snapFixture(1, snapTestRegionID)}}
		oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
			return nil, obaapi.ErrNotFound
		}}
		ctx, cancel := context.WithDeadline(context.Background(), snapBase)
		defer cancel()
		s := newSnapScheduler(repo, singleRegionFake(), oba)

		s.CheckAll(ctx)

		if len(repo.calls) != 0 {
			t.Errorf("repo calls = %+v, want none when sweep ctx deadline exceeded", repo.calls)
		}
	})
}

func TestSnapshotSchedulerSharesFreshTripLookupsWithinOneSweep(t *testing.T) {
	first := snapFixture(1, snapTestRegionID)
	first.VehicleIdentifier = "bus-1"
	second, nextStop, nextVehicle := first, first, first
	second.ID, nextStop.ID, nextVehicle.ID = 2, 3, 4
	second.UserIdentifier = "another-rider"
	nextStop.StopIdentifier = "another-stop"
	nextVehicle.VehicleIdentifier = "bus-2"
	repo := &fakeSnapRepo{reports: []Report{first, second, nextStop, nextVehicle}}
	oba := &fakeTripDetailsSource{}
	oba.fn = func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return json.RawMessage(fmt.Sprintf(`{"current_time":%d}`, len(oba.queries))), nil
	}
	s := newSnapScheduler(repo, singleRegionFake(), oba)
	s.CheckAll(t.Context())
	if len(oba.queries) != 3 {
		t.Errorf("OBA queries = %d, want 3 for distinct lookups", len(oba.queries))
	}
	captured := repo.callsOf("captured")
	if len(captured) != 4 {
		t.Fatalf("captured %d reports, want 4", len(captured))
	}
	if captured[0].snapshotJSON != captured[1].snapshotJSON || captured[1].snapshotJSON == captured[2].snapshotJSON || captured[2].snapshotJSON == captured[3].snapshotJSON {
		t.Errorf("captures = %+v; only the two reports of the same visit should share an observation", captured)
	}
	repo.reports = []Report{first}
	s.CheckAll(t.Context())
	if len(oba.queries) != 4 {
		t.Errorf("queries after second sweep = %d, want 4", len(oba.queries))
	}
}

func TestObservationRetainsCaptureTimeAndExpiresWithinSlowSweep(t *testing.T) {
	now := snapBase
	oba := &fakeTripDetailsSource{fn: func(context.Context, regions.Region, obaapi.TripDetailsQuery) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}}
	s := &SnapshotScheduler{OBA: oba, Now: func() time.Time { return now }}
	cache := make(map[snapshotRequest]observation)
	lookup := func() observation {
		t.Helper()
		seen, err := s.lookupObservation(t.Context(), cache, snapTestRegion, "vehicle", obaapi.TripDetailsQuery{TripID: "trip"})
		if err != nil {
			t.Fatal(err)
		}
		return seen
	}
	first := lookup()
	now = now.Add(SnapshotInterval / 2)
	if second := lookup(); second.at != first.at {
		t.Fatal("shared observation got a new capture time")
	}
	now = snapBase.Add(SnapshotInterval)
	if fresh := lookup(); fresh.at != now || len(oba.queries) != 2 {
		t.Errorf("fresh capture time = %v, calls = %d; want %v, 2", fresh.at, len(oba.queries), now)
	}
}

func (r *fakeSnapRepo) ExportWindowSnapshot(context.Context, int64, ExportWindow, func(map[TripKey]int, func(int64, int) ([]Report, error)) error) error {
	panic("not used by the scheduler")
}
