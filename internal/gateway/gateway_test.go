package gateway_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/gateway"
)

var t0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// memRepo is an in-memory gateway.Repository.
type memRepo struct {
	mu       sync.Mutex
	probes   []gateway.Probe
	prunedTo time.Time
}

func (m *memRepo) RecordProbe(_ context.Context, p gateway.Probe) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probes = append(m.probes, p)
	return nil
}
func (m *memRepo) LatestProbe(context.Context, time.Time) (gateway.Probe, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.probes) == 0 {
		return gateway.Probe{}, false, nil
	}
	return m.probes[len(m.probes)-1], true, nil
}
func (m *memRepo) Uptime(context.Context, time.Time, time.Time) (int64, int64, error) {
	return 0, 0, nil
}
func (m *memRepo) Availability(context.Context, time.Time, time.Time, time.Duration) ([]gateway.AvailabilityBucket, error) {
	return nil, nil
}
func (m *memRepo) PruneProbes(_ context.Context, before time.Time) (int64, error) {
	m.prunedTo = before
	return 0, nil
}

func gorushStub(t *testing.T, healthStatus int, stats string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(healthStatus)
		case "/api/stat/app":
			if stats == "" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(stats))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const appStats = `{"version":"v1.18.9","busy_workers":2,"queue_usage":7,"success_tasks":155,"failure_tasks":5,
  "submitted_tasks":160,"total_count":160,"ios":{"push_success":80,"push_error":2},
  "android":{"push_success":65,"push_error":3},"huawei":{"push_success":0,"push_error":0}}`

func TestProbeRecordsHealthAndStats(t *testing.T) {
	t.Parallel()
	repo := &memRepo{}
	p := gateway.NewProber(gorushStub(t, http.StatusOK, appStats).URL, nil, repo, func() time.Time { return t0 }, slog.New(slog.DiscardHandler))
	p.RunOnce(context.Background())
	got, ok, _ := repo.LatestProbe(context.Background(), t0)
	if !ok || !got.Up || !got.CheckedAt.Equal(t0) {
		t.Fatalf("probe = %+v, want up at %v", got, t0)
	}
	queueUsage := int64(7)
	want := &gateway.Stats{BusyWorkers: 2, QueueUsage: &queueUsage, IOSSuccess: 80, IOSError: 2, AndroidSuccess: 65, AndroidError: 3}
	if !reflect.DeepEqual(got.Stats, want) {
		t.Errorf("stats = %+v, want %+v", got.Stats, want)
	}
	if !repo.prunedTo.Equal(t0.Add(-gateway.Retention)) {
		t.Errorf("pruned to %v, want %v", repo.prunedTo, t0.Add(-gateway.Retention))
	}
}

func TestProbeDownAndStatsUnavailable(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		health    int
		stats     string
		wantUp    bool
		wantStats bool
	}{
		"health 503":             {http.StatusServiceUnavailable, appStats, false, true},
		"stats endpoint failing": {http.StatusOK, "", true, false},
		"stats not JSON":         {http.StatusOK, "<html>", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := &memRepo{}
			p := gateway.NewProber(gorushStub(t, tc.health, tc.stats).URL, nil, repo, func() time.Time { return t0 }, slog.New(slog.DiscardHandler))
			p.RunOnce(context.Background())
			got, ok, _ := repo.LatestProbe(context.Background(), t0)
			if !ok || got.Up != tc.wantUp || (got.Stats != nil) != tc.wantStats {
				t.Errorf("probe = %+v, want up=%v stats=%v", got, tc.wantUp, tc.wantStats)
			}
		})
	}
}

func TestProbeUnreachableIsDown(t *testing.T) {
	t.Parallel()
	srv := gorushStub(t, http.StatusOK, appStats)
	url := srv.URL
	srv.Close()
	repo := &memRepo{}
	gateway.NewProber(url, nil, repo, func() time.Time { return t0 }, slog.New(slog.DiscardHandler)).RunOnce(context.Background())
	if got, ok, _ := repo.LatestProbe(context.Background(), t0); !ok || got.Up || got.Stats != nil {
		t.Errorf("probe of a dead gateway = %+v, want recorded down with no stats", got)
	}
}

func TestNewProberNormalizesBaseURL(t *testing.T) {
	t.Parallel()
	srv := gorushStub(t, http.StatusOK, appStats)
	repo := &memRepo{}
	// A bare host:port (Render's fromService hostport) and a trailing slash.
	gateway.NewProber(srv.Listener.Addr().String()+"/", nil, repo, func() time.Time { return t0 }, slog.New(slog.DiscardHandler)).RunOnce(context.Background())
	if got, ok, _ := repo.LatestProbe(context.Background(), t0); !ok || !got.Up {
		t.Errorf("probe via bare host:port = %+v, want up", got)
	}
}
