package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/donations"
	"github.com/OneBusAway/sidecar/internal/httpapi"
	"github.com/OneBusAway/sidecar/internal/ratelimit"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

type donationGateway struct {
	last    donations.Request // reconstructed from the calls
	fail    bool
	failErr error
}

func (g *donationGateway) CreateCustomer(_ context.Context, email, name string) (string, error) {
	g.last.Email, g.last.Name = email, name
	if g.failErr != nil {
		return "", g.failErr
	}
	if g.fail {
		return "", errors.New("stripe down")
	}
	return "cus_1", nil
}
func (g *donationGateway) CreatePaymentIntent(_ context.Context, _ string, amount int64, _ string) (string, error) {
	g.last.AmountCents = amount
	return "pi_secret", nil
}
func (g *donationGateway) CreateEphemeralKey(context.Context, string) (string, error) {
	return "ek_secret", nil
}
func (g *donationGateway) CreateSubscription(_ context.Context, _ string, amount int64) (string, error) {
	g.last.AmountCents, g.last.Recurring = amount, true
	return "sub_secret", nil
}

func newDonationsServer(t *testing.T, live, test *donationGateway) http.Handler {
	t.Helper()
	store := sqlitetest.Open(t)
	svc := &donations.Service{Live: live, NewID: func() string { return "11111111-2222-3333-4444-555555555555" }}
	if test != nil {
		svc.Test = test
	}
	return httpapi.NewRouter(httpapi.Deps{
		Alerts:          store.Alerts(),
		Regions:         store.Regions(),
		Donations:       svc,
		DonationLimiter: ratelimit.New(2, time.Minute),
		Now:             func() time.Time { return base },
		Logger:          slog.New(slog.DiscardHandler),
	})
}

func postDonation(h http.Handler, body, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/payment_intents", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// The exact bodies the iOS app sends: amount as a number, test_mode as a
// string, frequency "onetime" or "recurring".
const iosOneTime = `{"donation_amount_in_cents":500,"donation_frequency":"onetime","name":"Jane Rider","email":"jane@example.com","test_mode":"0"}`
const iosRecurring = `{"donation_amount_in_cents":1000,"donation_frequency":"recurring","name":"Jane Rider","email":"jane@example.com","test_mode":"1"}`

func TestDonations_OneTime(t *testing.T) {
	t.Parallel()
	live := &donationGateway{}
	rec := postDonation(newDonationsServer(t, live, nil), iosOneTime, "203.0.113.1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["client_secret"] != "pi_secret" || got["id"] != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("body %v", got)
	}
	if _, has := got["customer_id"]; has {
		t.Fatalf("one-time response carries customer_id: %v", got)
	}
	if live.last.AmountCents != 500 || live.last.Email != "jane@example.com" || live.last.Name != "Jane Rider" {
		t.Fatalf("gateway saw %+v", live.last)
	}
}

func TestDonations_RecurringRoutesToTestKey(t *testing.T) {
	t.Parallel()
	live, test := &donationGateway{}, &donationGateway{}
	rec := postDonation(newDonationsServer(t, live, test), iosRecurring, "203.0.113.1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got["client_secret"] != "sub_secret" || got["customer_id"] != "cus_1" || got["ephemeral_key"] != "ek_secret" {
		t.Fatalf("body %v", got)
	}
	if live.last.Email != "" || !test.last.Recurring || test.last.AmountCents != 1000 {
		t.Fatalf("live=%+v test=%+v", live.last, test.last)
	}
}

func TestDonations_Errors(t *testing.T) {
	t.Parallel()
	h := newDonationsServer(t, &donationGateway{fail: true}, nil)
	if rec := postDonation(h, "{not json", "203.0.113.1"); rec.Code != http.StatusBadRequest {
		t.Errorf("malformed body: %d", rec.Code)
	}
	if rec := postDonation(h, `{"donation_amount_in_cents":"lots","email":"a@b"}`, "203.0.113.2"); rec.Code != http.StatusBadRequest {
		t.Errorf("non-integer amount: %d", rec.Code)
	}
	if rec := postDonation(h, `{"donation_amount_in_cents":0,"email":"a@b"}`, "203.0.113.3"); rec.Code != http.StatusBadRequest {
		t.Errorf("zero amount: %d", rec.Code)
	}
	// Stripe failure: 500, empty body (spec section 11).
	rec := postDonation(h, iosOneTime, "203.0.113.4")
	if rec.Code != http.StatusInternalServerError || rec.Body.Len() != 0 {
		t.Errorf("gateway failure: %d %q", rec.Code, rec.Body.String())
	}
	// test_mode with no test gateway is also a 500, not a silent live charge.
	rec = postDonation(h, iosRecurring, "203.0.113.5")
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("test mode without test key: %d", rec.Code)
	}
}

func TestDonations_ThrottleAndAbsence(t *testing.T) {
	t.Parallel()
	h := newDonationsServer(t, &donationGateway{}, nil)
	postDonation(h, iosOneTime, "203.0.113.9")
	postDonation(h, iosOneTime, "203.0.113.9")
	if rec := postDonation(h, iosOneTime, "203.0.113.9"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("third request: %d, want 429", rec.Code)
	}
	store := sqlitetest.Open(t)
	off := httpapi.NewRouter(httpapi.Deps{Alerts: store.Alerts(), Regions: store.Regions(), Now: func() time.Time { return base }, Logger: slog.New(slog.DiscardHandler)})
	if rec := postDonation(off, iosOneTime, "203.0.113.9"); rec.Code != http.StatusNotFound {
		t.Errorf("unconfigured deployment: %d, want 404", rec.Code)
	}
}

// TestDonations_TestModeSpellings pins which test_mode encodings route to
// the test key: a wrong answer here charges a real card during testing.
func TestDonations_TestModeSpellings(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		`"1"`: true, `"true"`: true, `"T"`: true, `"on"`: true, `true`: true,
		`"0"`: false, `"false"`: false, `false`: false, `"yes"`: false, `null`: false, ``: false,
	}
	for raw, wantTest := range cases {
		live, test := &donationGateway{}, &donationGateway{}
		h := newDonationsServer(t, live, test)
		body := `{"donation_amount_in_cents":"500","donation_frequency":"onetime","name":"x","email":"x@example.com"`
		if raw != `` {
			body += `,"test_mode":` + raw
		}
		body += `}`
		rec := postDonation(h, body, "203.0.113.7")
		if rec.Code != http.StatusOK {
			t.Errorf("test_mode=%s: status %d %s", raw, rec.Code, rec.Body.String())
			continue
		}
		if gotTest := test.last.Email != ""; gotTest != wantTest {
			t.Errorf("test_mode=%s routed to test=%v, want %v", raw, gotTest, wantTest)
		}
	}
	// A fractional amount is rejected.
	rec := postDonation(newDonationsServer(t, &donationGateway{}, nil), `{"donation_amount_in_cents":500.5,"email":"x@example.com"}`, "203.0.113.8")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("fractional amount: %d", rec.Code)
	}
}

// TestDonations_RejectsOutOfRangeBeforeStripe (SC-04): a bad amount or
// email is a 400 with no Stripe object created.
func TestDonations_RejectsOutOfRangeBeforeStripe(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"donation_amount_in_cents":1,"donation_frequency":"onetime","name":"J","email":"jane@example.com"}`,
		`{"donation_amount_in_cents":100000000,"donation_frequency":"onetime","name":"J","email":"jane@example.com"}`,
		`{"donation_amount_in_cents":500,"donation_frequency":"onetime","name":"J","email":"@"}`,
	} {
		live := &donationGateway{}
		rec := postDonation(newDonationsServer(t, live, nil), body, "203.0.113.1")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, rec.Code)
		}
		if live.last != (donations.Request{}) {
			t.Errorf("%s: gateway was called: %+v", body, live.last)
		}
	}
}

// TestDonations_GlobalDailyCap (SC-04): per-IP throttling does not stop a
// distributed card-testing run, so valid requests also share one
// server-wide daily bucket; past it every caller gets a 429 and Stripe is
// not called. Invalid requests do not consume it.
func TestDonations_GlobalDailyCap(t *testing.T) {
	t.Parallel()
	live := &donationGateway{}
	store := sqlitetest.Open(t)
	h := httpapi.NewRouter(httpapi.Deps{
		Alerts:               store.Alerts(),
		Regions:              store.Regions(),
		Donations:            &donations.Service{Live: live, NewID: func() string { return "id" }},
		DonationLimiter:      ratelimit.New(100, time.Minute),
		DonationDailyLimiter: ratelimit.New(2, 24*time.Hour),
		Now:                  func() time.Time { return base },
		Logger:               slog.New(slog.DiscardHandler),
	})
	bad := `{"donation_amount_in_cents":1,"donation_frequency":"onetime","name":"J","email":"jane@example.com"}`
	postDonation(h, bad, "203.0.113.9")
	for i, ip := range []string{"203.0.113.1", "203.0.113.2"} {
		if rec := postDonation(h, iosOneTime, ip); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status %d", i, rec.Code)
		}
	}
	live.last = donations.Request{}
	if rec := postDonation(h, iosOneTime, "203.0.113.3"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third valid request from a fresh address: status %d, want 429", rec.Code)
	}
	if live.last != (donations.Request{}) {
		t.Errorf("gateway called past the daily cap: %+v", live.last)
	}
}

// TestDonations_CancellationLogging verifies that client disconnects and
// request-context cause cancellations log at Info rather than Error (keeping
// shutdown/disconnects out of error tracking), while timeouts and real Stripe
// failures still log at Error.
func TestDonations_CancellationLogging(t *testing.T) {
	t.Parallel()

	shutdownCause := errors.New("terminated signal received")
	cancelledCtx, cancel := context.WithCancelCause(context.Background())
	cancel(shutdownCause)

	cases := []struct {
		name    string
		ctx     context.Context
		failErr error
		want    string
		wantNot string
	}{
		{"context.Canceled logs Info", context.Background(), context.Canceled, `level=INFO msg="httpapi: donation abandoned by client"`, "level=ERROR"},
		{"request context cause logs Info", cancelledCtx, shutdownCause, `level=INFO msg="httpapi: donation abandoned by client"`, "level=ERROR"},
		{"deadline exceeded stays Error", context.Background(), context.DeadlineExceeded, `level=ERROR msg="httpapi: donation"`, "abandoned by client"},
		{"unrelated error on cancelled ctx stays Error", cancelledCtx, errors.New("stripe 502"), `level=ERROR msg="httpapi: donation"`, "abandoned by client"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			store := sqlitetest.Open(t)
			live := &donationGateway{failErr: tc.failErr}
			h := httpapi.NewRouter(httpapi.Deps{
				Alerts:          store.Alerts(),
				Regions:         store.Regions(),
				Donations:       &donations.Service{Live: live, NewID: func() string { return "id" }},
				DonationLimiter: ratelimit.New(10, time.Minute),
				Now:             func() time.Time { return base },
				Logger:          slog.New(slog.NewTextHandler(&buf, nil)),
			})
			req := httptest.NewRequestWithContext(tc.ctx, http.MethodPost, "/api/v1/payment_intents", strings.NewReader(iosOneTime))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "203.0.113.10:1234"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", rec.Code)
			}
			gotLog := buf.String()
			if !strings.Contains(gotLog, tc.want) {
				t.Errorf("log = %q, want %q", gotLog, tc.want)
			}
			if strings.Contains(gotLog, tc.wantNot) {
				t.Errorf("log = %q, must not contain %q", gotLog, tc.wantNot)
			}
		})
	}
}

// TestNewRouter_DonationsRequireNow verifies that wiring Deps.Donations without
// Deps.Now fails loudly at router construction rather than panicking inside the
// first POST /api/v1/payment_intents handler via throttleByIP or DailyLimiter.
func TestNewRouter_DonationsRequireNow(t *testing.T) {
	t.Parallel()

	svc := &donations.Service{
		Live:  &donationGateway{},
		NewID: func() string { return "id" },
	}

	t.Run("donations without now panics", func(t *testing.T) {
		t.Parallel()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("NewRouter returned normally with Donations set and Now nil")
			}
			msg, ok := r.(string)
			if !ok || !strings.Contains(msg, "Deps.Now") || !strings.Contains(msg, "Deps.Donations") {
				t.Errorf("panic value = %v, want a message naming Deps.Now and Deps.Donations", r)
			}
		}()
		httpapi.NewRouter(httpapi.Deps{
			Donations: svc,
			Logger:    slog.New(slog.DiscardHandler),
		})
	})

	t.Run("donations with now succeeds", func(t *testing.T) {
		t.Parallel()
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("NewRouter panicked with Donations and Now set: %v", r)
			}
		}()
		httpapi.NewRouter(httpapi.Deps{
			Donations: svc,
			Now:       func() time.Time { return base },
			Logger:    slog.New(slog.DiscardHandler),
		})
	})
}
