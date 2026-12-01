package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/cache"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/vehicles"
)

// serverErrorCases is shared by the helper tests below. The canceled case is
// SIDECAR-2: a rider's app dropping the connection while the region lookup
// was in flight surfaced as "sqlite: get region 1: context canceled" and was
// logged at Error, so every routine disconnect became a Sentry event.
var serverErrorCases = []struct {
	name    string
	err     error
	want    string
	wantNot string
}{
	{"store call cut off by the client going away logs at Warn",
		fmt.Errorf("sqlite: get region 1: %w", context.Canceled), "level=WARN", "level=ERROR"},
	{"store timeout is a real failure and logs at Error",
		fmt.Errorf("sqlite: get region 1: %w", context.DeadlineExceeded), "level=ERROR", "level=WARN"},
	{"plain store failure logs at Error",
		errors.New("sqlite: database is locked"), "level=ERROR", "level=WARN"},
}

func assertLevel(t *testing.T, log, want, wantNot string) {
	t.Helper()
	if !strings.Contains(log, want) {
		t.Errorf("log = %q, want it to contain %q", log, want)
	}
	if strings.Contains(log, wantNot) {
		t.Errorf("log = %q, want it NOT to contain %q", log, wantNot)
	}
}

func TestServerErrorHelpersDemoteCancellation(t *testing.T) {
	for _, tc := range serverErrorCases {
		t.Run("writeServerError/"+tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			rec := httptest.NewRecorder()
			writeServerError(context.Background(), rec, slog.New(slog.NewTextHandler(&buf, nil)), 1, "get region", tc.err)
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("status = %d, want 500", rec.Code)
			}
			assertLevel(t, buf.String(), tc.want, tc.wantNot)
		})
		t.Run("serverErrorJSON/"+tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			rec := httptest.NewRecorder()
			serverErrorJSON(context.Background(), rec, slog.New(slog.NewTextHandler(&buf, nil)), "get region", tc.err)
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("status = %d, want 500", rec.Code)
			}
			assertLevel(t, buf.String(), tc.want, tc.wantNot)
		})
	}
}

// TestResolveRegionDemotesCancellation drives the rider-facing path end to
// end, so a call site that bypasses the helper's ctx (passing
// context.Background() instead of r.Context(), say) is caught too.
func TestResolveRegionDemotesCancellation(t *testing.T) {
	for _, tc := range serverErrorCases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
			svc := vehicles.NewService(&fakeOBA{},
				cache.New[[]obaapi.Vehicle](30*time.Minute, 8, 12*time.Second, now),
				cache.New[[]vehicles.Match](5*time.Minute, 64, 13*time.Second, now),
				discardLogger(),
			)
			srv := NewRouter(Deps{
				Regions:  erroringRegions{err: tc.err},
				Vehicles: svc,
				Now:      now,
				Logger:   slog.New(slog.NewTextHandler(&buf, nil)),
			})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("status = %d, want 500", rec.Code)
			}
			assertLevel(t, buf.String(), tc.want, tc.wantNot)
		})
	}
}
