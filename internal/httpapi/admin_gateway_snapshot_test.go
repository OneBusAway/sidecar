package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/gateway"
)

func (failingGateway) HealthSnapshot(context.Context, time.Time, time.Time) (gateway.HealthSnapshot, error) {
	return gateway.HealthSnapshot{}, errStoreBroken
}

type gatewayProbeAfterRead struct{ gateway.Repository }

func (g gatewayProbeAfterRead) LatestProbe(ctx context.Context, through time.Time) (gateway.Probe, bool, error) {
	probe, found, err := g.Repository.LatestProbe(ctx, through)
	if err != nil || found {
		return probe, found, err
	}
	return probe, found, g.RecordProbe(ctx, gateway.Probe{CheckedAt: through, Up: true})
}

func TestAdminGatewayUsesOneObservationSnapshot(t *testing.T) {
	t.Parallel()

	f := newAdminFixtureWith(t, true, func(d *Deps) {
		d.Gateway = gatewayProbeAfterRead{Repository: d.Gateway}
	})
	const path = "/api/admin/v1/gateway"
	got := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	if got["up"] != nil || got["checked_at"] != nil || got["uptime_24h"] != nil {
		t.Fatalf("status before a probe commit = %v, want all observations unknown", got)
	}

	f.seedProbe(t, gateway.Probe{CheckedAt: testNow, Up: true})
	got = object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	if got["up"] != true || got["checked_at"] != formatInstant(testNow) || got["uptime_24h"] != float64(1) {
		t.Errorf("status after a probe commit = %v, want latest probe and uptime to agree", got)
	}
}
