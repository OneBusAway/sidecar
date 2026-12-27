package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/weather"
)

type weatherUnitsProvider struct {
	usCalls atomic.Int64
	siCalls atomic.Int64
}

func (f *weatherUnitsProvider) Fetch(ctx context.Context, at regions.LatLon) (weather.Snapshot, error) {
	return f.FetchWithUnits(ctx, at, "us")
}

func (f *weatherUnitsProvider) FetchWithUnits(_ context.Context, _ regions.LatLon, units string) (weather.Snapshot, error) {
	out := sampleSnapshot(testNow)
	out.Units = units
	switch units {
	case "us":
		f.usCalls.Add(1)
		out.Current.Temperature = 68
	case "si":
		f.siCalls.Add(1)
		out.Current.Temperature = 20
	}
	return out, nil
}

func TestWeatherRequestsAndCachesTheSelectedUnitSystem(t *testing.T) {
	t.Parallel()
	upstream := &weatherUnitsProvider{}
	handler := newWeatherTestServer(t, upstream, newTestRegions(t, weatherRegion()))
	const path = "/api/v1/regions/1/weather"
	for _, tc := range []struct {
		suffix      string
		units       string
		temperature float64
	}{
		{units: "us", temperature: 68},
		{suffix: "?units=si", units: "si", temperature: 20},
		{suffix: ".json?units=si", units: "si", temperature: 20},
		{suffix: "?units=us", units: "us", temperature: 68},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+tc.suffix, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d: %s", tc.suffix, rec.Code, rec.Body.String())
		}
		var forecast forecastJSON
		if err := json.Unmarshal(rec.Body.Bytes(), &forecast); err != nil {
			t.Fatal(err)
		}
		if forecast.Units != tc.units || forecast.CurrentForecast.Temperature != tc.temperature {
			t.Errorf("%s units/temperature = %q/%v, want %q/%v", tc.suffix,
				forecast.Units, forecast.CurrentForecast.Temperature, tc.units, tc.temperature)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+"?units=bogus", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid units status = %d, want 400", rec.Code)
	}
	if us, si := upstream.usCalls.Load(), upstream.siCalls.Load(); us != 1 || si != 1 {
		t.Errorf("upstream calls = %d us, %d si, want 1 each", us, si)
	}
}
