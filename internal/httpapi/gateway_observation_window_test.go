package httpapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/gateway"
)

func TestGatewayIgnoresObservationsBeyondRequestTime(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow.Add(time.Hour), Up: true})
	read := func() map[string]any {
		return object(t, f.do(http.MethodGet, "/api/admin/v1/gateway", ""), http.StatusOK)
	}
	if got := read(); got["up"] != nil || got["uptime_24h"] != nil {
		t.Errorf("future probe shown as current: %v", got)
	}
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow, Up: false})
	if got := read(); got["up"] != false || got["uptime_24h"] != float64(0) || got["checked_at"] != formatInstant(testNow) {
		t.Errorf("current failure missing: %v", got)
	}
}
