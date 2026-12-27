package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestWeatherRevalidation(t *testing.T) {
	region := weatherRegion()
	region2 := weatherRegion()
	region2.ID = 2
	region2.Name = "Eastside"
	regs := newTestRegions(t, region, region2)
	provider := &fakeProvider{snap: sampleSnapshot(time.Date(2026, 1, 9, 14, 31, 0, 0, time.UTC))}
	server := newWeatherTestServer(t, provider, regs)
	get := func(server http.Handler, path string, matches ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/"+path, nil)
		for _, match := range matches {
			req.Header.Add("If-None-Match", match)
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	initial := get(server, "1/weather")
	tag := initial.Header().Get("ETag")
	if initial.Code != http.StatusOK || tag == "" || initial.Body.Len() == 0 {
		t.Fatalf("initial status = %d, ETag = %q, body bytes = %d", initial.Code, tag, initial.Body.Len())
	}
	revalidation := get(server, "1/weather.json", `"another"`, tag)
	if revalidation.Code != http.StatusNotModified || revalidation.Body.Len() != 0 || revalidation.Header().Get("ETag") != tag {
		t.Fatalf("revalidation status = %d, ETag = %q, body bytes = %d", revalidation.Code, revalidation.Header().Get("ETag"), revalidation.Body.Len())
	}
	if initial.Header().Get("Cache-Control") != revalidation.Header().Get("Cache-Control") {
		t.Fatal("revalidation cache policy differs from the cached response")
	}
	if other := get(server, "2/weather", tag); other.Code != http.StatusOK || other.Header().Get("ETag") == tag {
		t.Fatalf("another region with the same provider snapshot matched: status %d", other.Code)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("unexpected provider calls: %d", provider.calls.Load())
	}

	region.Name = "Renamed Sound"
	if err := regs.UpsertFromDirectory(context.Background(), []regions.Region{region, region2}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if updated := get(server, "1/weather", tag); updated.Code != http.StatusOK || updated.Header().Get("ETag") == tag {
		t.Fatalf("region rename did not update the representation: status %d", updated.Code)
	}
	fresh := &fakeProvider{snap: sampleSnapshot(time.Date(2026, 1, 9, 15, 0, 0, 0, time.UTC))}
	fresh.snap.TodaySummary = "Clearing later."
	newServer := newWeatherTestServer(t, fresh, regs)
	renamedTag := get(server, "1/weather").Header().Get("ETag")
	if updated := get(newServer, "1/weather", renamedTag); updated.Code != http.StatusOK || updated.Header().Get("ETag") == renamedTag {
		t.Fatalf("new forecast did not update the representation: status %d", updated.Code)
	}

	unavailable := newWeatherTestServer(t, nil, regs)
	if failure := get(unavailable, "1/weather", "*"); failure.Code != http.StatusForbidden || failure.Header().Get("ETag") != "" {
		t.Fatalf("unavailable forecast status = %d, ETag = %q", failure.Code, failure.Header().Get("ETag"))
	}
	if missing := get(server, "99/weather", "*"); missing.Code != http.StatusNotFound {
		t.Fatalf("unknown region status = %d", missing.Code)
	}
}
