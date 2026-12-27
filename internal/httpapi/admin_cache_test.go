package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/cache"
	"github.com/OneBusAway/sidecar/internal/weather"
)

func TestAdminCacheStatus(t *testing.T) {
	const path = "/api/admin/v1/cache"
	provider := &fakeProvider{snap: sampleSnapshot(testNow)}
	w := weather.NewService(provider, cache.New[weather.Snapshot](time.Minute, 8, time.Second, func() time.Time { return testNow }))
	f := newAdminFixtureWithDeps(t, func(d *Deps) { d.Weather = w })

	// The first forecast loads from upstream. The second uses the cached value.
	for range 2 {
		if _, err := w.Snapshot(context.Background(), *weatherRegion().Centroid); err != nil {
			t.Fatal(err)
		}
	}
	result := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	forecast, ok := result["weather"].(map[string]any)
	if !ok {
		t.Fatalf("missing weather cache diagnostics: %v", result)
	}
	for name, want := range map[string]float64{"value_hits": 1, "fetch_successes": 1, "live_values": 1, "capacity": 8} {
		if got := forecast[name]; got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if len(result) != 1 {
		t.Fatalf("unexpected cache families: %v", result)
	}
	if got := sendTo(f.handler, http.MethodGet, path, "", nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous request = %d, want 401", got.Code)
	}
}
