package httpapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/gateway"
)

type gatewayStatsTransport struct{ queueUsage string }

func (g gatewayStatsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.URL.Path == "/api/stat/app" {
		body = `{"version":"v1.22.0","busy_workers":2,
			"ios":{"push_success":80,"push_error":2},
			"android":{"push_success":65,"push_error":3}` + g.queueUsage + `}`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestAdminGateway_QueueUsageRequiresReportedMetric(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, queueUsage string
		want             any
	}{
		{name: "absent from pinned gorush", want: nil},
		{name: "reported zero", queueUsage: `,"queue_usage":0`, want: float64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFullAdminFixture(t)
			client := &http.Client{Transport: gatewayStatsTransport{queueUsage: tc.queueUsage}}
			prober := gateway.NewProber("http://gorush.example", client, f.store.Gateway(), func() time.Time { return testNow }, slog.New(slog.DiscardHandler))
			prober.RunOnce(context.Background())
			got := object(t, f.do(http.MethodGet, "/api/admin/v1/gateway", ""), http.StatusOK)
			if got["queue_usage"] != tc.want || got["busy_workers"] != float64(2) || got["up"] != true {
				t.Errorf("gateway = %v, want queue_usage %v, busy_workers 2 and up true", got, tc.want)
			}
		})
	}
}

func (f *adminFixture) seedProbe(t *testing.T, p gateway.Probe) {
	t.Helper()
	if err := f.store.Gateway().RecordProbe(context.Background(), p); err != nil {
		t.Fatalf("seed probe: %v", err)
	}
}

func TestAdminGateway_Health(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)

	// No probe yet: every fact is unknown (null), not a reassuring zero.
	empty := object(t, f.do(http.MethodGet, "/api/admin/v1/gateway", ""), http.StatusOK)
	assertKeys(t, "gateway", empty, []string{"up", "checked_at", "uptime_24h", "busy_workers", "queue_usage", "totals"})
	for k, v := range empty {
		if v != nil {
			t.Errorf("before any probe %s = %v, want null", k, v)
		}
	}

	queueUsage := int64(7)
	stats := gateway.Stats{BusyWorkers: 2, QueueUsage: &queueUsage, IOSSuccess: 80, IOSError: 2, AndroidSuccess: 65, AndroidError: 3}
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow.Add(-30 * time.Hour), Up: false}) // outside the day
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow.Add(-2 * time.Hour), Up: false})
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow.Add(-time.Hour), Up: true})
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow.Add(-30 * time.Second), Up: true, Stats: &stats})

	got := object(t, f.do(http.MethodGet, "/api/admin/v1/gateway", ""), http.StatusOK)
	if got["up"] != true || got["checked_at"] != formatInstant(testNow.Add(-30*time.Second)) ||
		got["busy_workers"] != float64(2) || got["queue_usage"] != float64(7) {
		t.Errorf("gateway = %v", got)
	}
	if uptime, _ := got["uptime_24h"].(float64); uptime < 0.666 || uptime > 0.667 {
		t.Errorf("uptime_24h = %v, want 2/3", got["uptime_24h"])
	}
	totals, _ := got["totals"].(map[string]any)
	assertKeys(t, "totals", totals, []string{"ios_success", "ios_error", "android_success", "android_error"})
	if totals["ios_success"] != float64(80) || totals["ios_error"] != float64(2) || totals["android_success"] != float64(65) || totals["android_error"] != float64(3) {
		t.Errorf("totals = %v", totals)
	}
}

func TestAdminGateway_AvailabilityHistory(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	start := testNow.Add(-15 * time.Minute)
	for _, p := range []gateway.Probe{
		{CheckedAt: start, Up: true},
		{CheckedAt: start.Add(time.Minute), Up: true},
		{CheckedAt: start.Add(3 * time.Minute), Up: false},
		{CheckedAt: start.Add(11 * time.Minute), Up: false},
		{CheckedAt: testNow, Up: true},
	} {
		f.seedProbe(t, p)
	}
	query := url.Values{
		"since":        {start.Add(500 * time.Millisecond).Format(time.RFC3339Nano)},
		"until":        {testNow.Format(time.RFC3339)},
		"step_seconds": {"300"},
	}
	path := "/api/admin/v1/gateway/history?" + query.Encode()
	regionKey := "Bearer " + f.mintRegionKey(t, regionPuget)
	body := object(t, sendBearer(f.handler, http.MethodGet, path, "", regionKey), http.StatusOK)
	got := objectsOf(t, body["buckets"])
	if len(got) != 3 {
		t.Fatalf("gateway history = %v, want three five-minute buckets", got)
	}
	want := []struct {
		probes float64
		uptime any
	}{
		{probes: 2, uptime: float64(0.5)},
		{probes: 0, uptime: nil},
		{probes: 1, uptime: float64(0)},
	}
	for i, bucket := range got {
		assertKeys(t, "gateway bucket", bucket, []string{"t", "probes", "uptime"})
		if bucket["t"] != formatInstant(start.Add(time.Duration(i)*5*time.Minute)) ||
			bucket["probes"] != want[i].probes || bucket["uptime"] != want[i].uptime {
			t.Errorf("bucket %d = %v, want %+v", i, bucket, want[i])
		}
	}
}

func TestAdminGateway_AvailabilityHistoryValidatesWindow(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	const path = "/api/admin/v1/gateway/history"
	for _, query := range []string{
		"since=2026-08-11T11:00:00",
		"since=" + instantParam(testNow.Add(-49*time.Hour)),
		"since=" + instantParam(testNow.Add(-100*time.Hour)) + "&until=" + instantParam(testNow.Add(-60*time.Hour)),
		"until=" + instantParam(testNow.Add(time.Second)),
		"step_seconds=59",
	} {
		if rec := f.do(http.MethodGet, path+"?"+query, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("invalid history window %s returned %d, want 400", query, rec.Code)
		}
	}
}

// TestAdminGateway_StaleProbeIsUnknown: a probe older than a few cycles
// means the prober stopped (no lease holder, no transport); its "up" says
// nothing about now, so it reads null, while checked_at still says when.
func TestAdminGateway_StaleProbeIsUnknown(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow.Add(-10 * time.Minute), Up: true})
	got := object(t, f.do(http.MethodGet, "/api/admin/v1/gateway", ""), http.StatusOK)
	if got["up"] != nil || got["checked_at"] != formatInstant(testNow.Add(-10*time.Minute)) || got["totals"] != nil {
		t.Errorf("stale gateway = %v, want up null with checked_at", got)
	}
}

// TestAdminGateway_AnyCredential: not region-scoped, so any region key,
// the service principal and an operator all read it; nobody else does.
func TestAdminGateway_AnyCredential(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	for name, auth := range map[string]string{
		"region 1 key": "Bearer " + f.mintRegionKey(t, regionPuget),
		"region 0 key": "Bearer " + f.mintRegionKey(t, regionTampa),
		"principal":    "Bearer " + f.mintPrincipal(t),
	} {
		if rec := sendBearer(f.handler, http.MethodGet, "/api/admin/v1/gateway", "", auth); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200; body = %s", name, rec.Code, rec.Body.String())
		}
	}
	if rec := sendTo(f.handler, http.MethodGet, "/api/admin/v1/gateway", "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: status = %d, want 401", rec.Code)
	}
}

// TestAdminGateway_AdvertisedOnlyWhenWired: "gateway" (and "region_pushes")
// appear in the region features only when a gorush URL wired them.
func TestAdminGateway_AdvertisedOnlyWhenWired(t *testing.T) {
	t.Parallel()
	full := newFullAdminFixture(t)
	if features := stringSet(t, object(t, full.do(http.MethodGet, "/api/admin/v1/regions/1", ""), http.StatusOK)["features"]); !features["gateway"] || !features["push_deliveries"] {
		t.Errorf("features %v missing gateway or push_deliveries", features)
	}
	bare := newAdminFixtureWith(t, true, func(d *Deps) { d.Gateway, d.AlertPushWaker = nil, nil })
	features := stringSet(t, object(t, bare.do(http.MethodGet, "/api/admin/v1/regions/1", ""), http.StatusOK)["features"])
	for _, absent := range []string{"gateway", "region_pushes"} {
		if features[absent] {
			t.Errorf("features %v advertises %q without a gorush URL", features, absent)
		}
	}
	if rec := bare.do(http.MethodGet, "/api/admin/v1/gateway", ""); rec.Code != http.StatusNotFound {
		t.Errorf("gateway route without a gorush URL: status = %d, want 404", rec.Code)
	}
}

// TestAdminGateway_TotalsHiddenFromRegionKeys: gorush's totals sum every
// region's pushes, so a region key -- which may read the gateway's health --
// gets "totals": null; the operator and the service principal see them.
func TestAdminGateway_TotalsHiddenFromRegionKeys(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	stats := gateway.Stats{BusyWorkers: 1, IOSSuccess: 80}
	f.seedProbe(t, gateway.Probe{CheckedAt: testNow.Add(-30 * time.Second), Up: true, Stats: &stats})

	keyed := object(t, sendBearer(f.handler, http.MethodGet, "/api/admin/v1/gateway", "", "Bearer "+f.mintRegionKey(t, regionPuget)), http.StatusOK)
	if keyed["totals"] != nil || keyed["up"] != true || keyed["busy_workers"] != float64(1) {
		t.Errorf("region key view = %v, want health without totals", keyed)
	}
	for name, view := range map[string]map[string]any{
		"operator":  object(t, f.do(http.MethodGet, "/api/admin/v1/gateway", ""), http.StatusOK),
		"principal": object(t, sendBearer(f.handler, http.MethodGet, "/api/admin/v1/gateway", "", "Bearer "+f.mintPrincipal(t)), http.StatusOK),
	} {
		if totals, _ := view["totals"].(map[string]any); totals["ios_success"] != float64(80) {
			t.Errorf("%s totals = %v, want them", name, view["totals"])
		}
	}
}
