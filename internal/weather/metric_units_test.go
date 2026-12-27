package weather

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestPirateWeatherRequestsMetricUnitsUpstream(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("units"); got != MetricUnits {
			t.Errorf("upstream units = %q, want %q", got, MetricUnits)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"currently":{"time":1767980400,"temperature":20,"apparentTemperature":18}}`))
	}))
	t.Cleanup(srv.Close)

	p := newPirateWeatherWithBase(srv.URL, sentinelKey, srv.Client(), fixedNow)
	got, err := p.FetchWithUnits(t.Context(), regions.LatLon{Lat: 1, Lon: 2}, MetricUnits)
	if err != nil {
		t.Fatal(err)
	}
	if got.Units != MetricUnits || got.Current.Temperature != 20 || got.Current.TemperatureFeelsLike != 18 {
		t.Errorf("metric forecast = %+v", got)
	}
}
