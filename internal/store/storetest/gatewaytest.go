package storetest

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/gateway"
)

// RunGatewayRepository exercises a gateway.Repository against the
// behavioral contract every engine must satisfy.
func RunGatewayRepository(t *testing.T, newStore func(*testing.T) gateway.Repository) {
	t.Helper()
	t.Run("LatestUptimeAndPrune", func(t *testing.T) { testGatewayLatestUptimePrune(t, newStore(t)) })
}

func testGatewayLatestUptimePrune(t *testing.T, repo gateway.Repository) {
	ctx := context.Background()
	if _, ok, err := repo.LatestProbe(ctx, base); err != nil || ok {
		t.Fatalf("LatestProbe on an empty store = %v, %v; want none", ok, err)
	}
	queueUsage := int64(2)
	stats := gateway.Stats{BusyWorkers: 1, QueueUsage: &queueUsage, IOSSuccess: 3, IOSError: 4, AndroidSuccess: 5, AndroidError: 6}
	for _, p := range []gateway.Probe{
		{CheckedAt: base.Add(-30 * time.Hour), Up: false},
		{CheckedAt: base.Add(-2 * time.Hour), Up: false},
		{CheckedAt: base.Add(-time.Hour), Up: true},
		{CheckedAt: base, Up: true, Stats: &stats},
	} {
		if err := repo.RecordProbe(ctx, p); err != nil {
			t.Fatalf("RecordProbe: %v", err)
		}
	}
	latest, ok, err := repo.LatestProbe(ctx, base)
	if err != nil || !ok || !latest.CheckedAt.Equal(base) || !latest.Up || !reflect.DeepEqual(latest.Stats, &stats) {
		t.Fatalf("LatestProbe = %+v, %v, %v", latest, ok, err)
	}
	up, total, err := repo.Uptime(ctx, base.Add(-24*time.Hour), base)
	if err != nil || up != 2 || total != 3 {
		t.Fatalf("Uptime(24h) = %d/%d, %v; want 2/3", up, total, err)
	}
	n, err := repo.PruneProbes(ctx, base.Add(-gateway.Retention+19*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("PruneProbes = %d, %v; want 1", n, err)
	}
	if _, total, err = repo.Uptime(ctx, base.Add(-100*time.Hour), base); err != nil || total != 3 {
		t.Errorf("probes left = %d, %v; want 3", total, err)
	}
	// A probe without stats reads back without them.
	if err = repo.RecordProbe(ctx, gateway.Probe{CheckedAt: base.Add(time.Minute), Up: true}); err != nil {
		t.Fatal(err)
	}
	if latest, _, err = repo.LatestProbe(ctx, base.Add(time.Minute)); err != nil || latest.Stats != nil {
		t.Errorf("stats = %+v, %v; want nil", latest.Stats, err)
	}
}
