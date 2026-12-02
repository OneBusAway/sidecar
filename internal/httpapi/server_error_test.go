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
	helpers := []struct {
		name string
		call func(w http.ResponseWriter, logger *slog.Logger, err error)
	}{
		{"writeServerError", func(w http.ResponseWriter, logger *slog.Logger, err error) {
			writeServerError(context.Background(), w, logger, 1, "get region", err)
		}},
		{"serverErrorJSON", func(w http.ResponseWriter, logger *slog.Logger, err error) {
			serverErrorJSON(context.Background(), w, logger, "get region", err)
		}},
	}
	for _, h := range helpers {
		for _, tc := range serverErrorCases {
			t.Run(h.name+"/"+tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				rec := httptest.NewRecorder()
				h.call(rec, slog.New(slog.NewTextHandler(&buf, nil)), tc.err)
				if rec.Code != http.StatusInternalServerError {
					t.Errorf("status = %d, want 500", rec.Code)
				}
				assertLevel(t, buf.String(), tc.want, tc.wantNot)
			})
		}
	}
}

// TestResolveRegionDemotesCancellation drives the rider-facing path end to
// end, so a call site that bypasses the helper's ctx (passing
// context.Background() instead of r.Context(), say) is caught too.
func TestResolveRegionDemotesCancellation(t *testing.T) {
	for _, tc := range serverErrorCases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			srv := newVehiclesTestServerWithLogger(t, &fakeOBA{}, erroringRegions{err: tc.err},
				slog.New(slog.NewTextHandler(&buf, nil)))
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("status = %d, want 500", rec.Code)
			}
			assertLevel(t, buf.String(), tc.want, tc.wantNot)
		})
	}
	// The cases above all wrap context.Canceled, which CancelLevel demotes
	// whatever ctx it is handed, so they cannot tell r.Context() from
	// context.Background(). An error carrying only the request context's
	// cancellation cause is demoted solely by matching that ctx, so this case
	// is the one that fails if a call site drops the request's ctx.
	t.Run("store call failing with the request context's cause logs at Warn", func(t *testing.T) {
		cause := errors.New("client went away")
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		var buf bytes.Buffer
		srv := newVehiclesTestServerWithLogger(t, &fakeOBA{},
			erroringRegions{err: fmt.Errorf("sqlite: get region 1: %w", cause)},
			slog.New(slog.NewTextHandler(&buf, nil)))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/regions/1/vehicles?query=436", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", rec.Code)
		}
		assertLevel(t, buf.String(), "level=WARN", "level=ERROR")
	})
}

// sanitizeToken rewrites an error whose text carries the token; the rewrite
// must still read as a cancellation, or every token-bearing call site
// (push registrations, alarms, live activities) logs a hang-up at Error.
func TestSanitizeTokenKeepsCancellation(t *testing.T) {
	const token = "tok-secret"
	for _, tc := range serverErrorCases {
		t.Run(tc.name, func(t *testing.T) {
			err := sanitizeToken(fmt.Errorf("store: %s: %w", token, tc.err), token)
			if strings.Contains(err.Error(), token) {
				t.Fatalf("sanitized error leaks the token: %v", err)
			}
			var buf bytes.Buffer
			writeServerError(context.Background(), httptest.NewRecorder(),
				slog.New(slog.NewTextHandler(&buf, nil)), 1, "delete push registration", err)
			assertLevel(t, buf.String(), tc.want, tc.wantNot)
		})
	}
}
