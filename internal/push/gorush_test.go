package push

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// newCaptureServer starts a gorush stand-in that records the first
// notification of each request. The handler reports failures with t.Errorf
// rather than t.Fatalf: Fatalf would stop only the handler goroutine and
// leave the client blocked on an unanswered request. Callers read the
// capture only after Send returns, so no synchronisation is needed.
func newCaptureServer(t *testing.T) (*httptest.Server, func() map[string]any) {
	t.Helper()
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("unmarshal body %s: %v", body, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		captured = req["notifications"].([]any)[0].(map[string]any)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server, func() map[string]any { return captured }
}

func TestGorushSendPostsExpectedJSON(t *testing.T) {
	var (
		capturedMethod string
		capturedPath   string
		capturedBody   []byte
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		var err error
		capturedBody, err = io.ReadAll(r.Body)
		if err != nil {
			// t.Fatalf would stop only this handler goroutine, leaving the
			// request without a response and the client blocked until its
			// timeout; the test would keep running on stale captures.
			t.Errorf("failed to read body in server: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	g := NewGorush(server.URL, "", server.Client())

	n := Notification{
		Tokens:   []string{"tok1"},
		Platform: PlatformIOS,
		Sandbox:  true,
		Title:    "OneBusAway",
		Message:  "The 44 to Ballard leaves in 10 minutes",
		Data: map[string]any{
			"arrival_and_departure": map[string]any{
				"region_id": 1,
			},
		},
	}

	err := g.Send(context.Background(), n)
	if err != nil {
		t.Fatalf("Send() returned unexpected error: %v", err)
	}

	if capturedMethod != http.MethodPost {
		t.Errorf("expected method POST, got %s", capturedMethod)
	}
	if capturedPath != "/api/push" {
		t.Errorf("expected path /api/push, got %s", capturedPath)
	}

	var reqBody map[string]any
	err = json.Unmarshal(capturedBody, &reqBody)
	if err != nil {
		t.Fatalf("failed to unmarshal body: %v", err)
	}

	notifs, ok := reqBody["notifications"].([]any)
	if !ok {
		t.Fatal("notifications is not an array")
	}
	if len(notifs) != 1 {
		t.Errorf("expected 1 notification, got %d", len(notifs))
	}

	notif, ok := notifs[0].(map[string]any)
	if !ok {
		t.Fatal("notification is not a map")
	}

	// Check tokens
	tokensAny := notif["tokens"]
	tokensSlice, ok := tokensAny.([]any)
	if !ok {
		t.Fatal("tokens is not a slice")
	}
	if len(tokensSlice) != 1 || tokensSlice[0] != "tok1" {
		t.Errorf("expected tokens [tok1], got %v", tokensSlice)
	}

	// Check platform
	platform, ok := notif["platform"].(float64)
	if !ok || platform != 1 {
		t.Errorf("expected platform 1, got %v", notif["platform"])
	}

	// Check title
	if notif["title"] != "OneBusAway" {
		t.Errorf("expected title OneBusAway, got %v", notif["title"])
	}

	// Check message
	if notif["message"] != "The 44 to Ballard leaves in 10 minutes" {
		t.Errorf("expected message, got %v", notif["message"])
	}

	// Check priority
	if notif["priority"] != "high" {
		t.Errorf("expected priority high, got %v", notif["priority"])
	}

	// Check development
	if notif["development"] != true {
		t.Errorf("expected development true, got %v", notif["development"])
	}

	// Check data
	data, ok := notif["data"].(map[string]any)
	if !ok {
		t.Fatal("data is not a map")
	}
	arrivalData, ok := data["arrival_and_departure"].(map[string]any)
	if !ok {
		t.Fatal("arrival_and_departure is not a map")
	}
	regionID, ok := arrivalData["region_id"].(float64)
	if !ok || regionID != 1 {
		t.Errorf("expected region_id 1, got %v", arrivalData["region_id"])
	}
}

// TestGorushOmitsDevelopment covers when the sandbox flag must not appear on
// the wire at all. `development` is omitempty, so a false value is absent --
// but the two cases get there differently: Android never sets it (the field
// is meaningless off APNs), while an iOS production send sets it to false.
// Both must produce a payload with no `development` key.
func TestGorushOmitsDevelopment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		platform     Platform
		sandbox      bool
		wantPlatform float64
	}{
		// Sandbox: true is garbage for Android -- the flag is APNs-only. It
		// is set deliberately: with false, a sender that wrongly forwarded
		// it would still produce an absent (omitempty) key and look correct.
		{"android never carries it", PlatformAndroid, true, 2},
		{"ios production sends false", PlatformIOS, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, captured := newCaptureServer(t)

			g := NewGorush(server.URL, "", server.Client())
			if err := g.Send(context.Background(), Notification{
				Tokens: []string{"tok1"}, Platform: tc.platform, Sandbox: tc.sandbox,
				Title: "Test", Message: "Test message",
			}); err != nil {
				t.Fatalf("Send() returned unexpected error: %v", err)
			}
			notif := captured()

			if platform, ok := notif["platform"].(float64); !ok || platform != tc.wantPlatform {
				t.Errorf("platform = %v, want %v", notif["platform"], tc.wantPlatform)
			}
			if _, hasDevelopment := notif["development"]; hasDevelopment {
				t.Errorf("development key present, want it omitted; payload = %v", notif)
			}
		})
	}
}

func TestGorushNon2xxIsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		// Response body echoes the token to test that it's NOT included in the error
		w.Write([]byte(`{"error":"invalid token tok1"}`))
	}))
	defer server.Close()

	g := NewGorush(server.URL, "", server.Client())

	n := Notification{
		Tokens:   []string{"tok1"},
		Platform: PlatformAndroid,
		Title:    "Test",
		Message:  "Test message",
	}

	err := g.Send(context.Background(), n)
	if err == nil {
		t.Fatal("Send() should have returned an error")
	}

	errMsg := err.Error()
	if !strings.Contains(errMsg, "400") {
		t.Errorf("error message should contain '400', got: %s", errMsg)
	}
	if strings.Contains(errMsg, "tok1") {
		t.Errorf("error message should not contain token 'tok1', got: %s", errMsg)
	}
}

// TestGorushSendTimesOutOnHungServer asserts Send returns an error rather
// than blocking forever when gorush accepts the connection but never
// responds -- the failure mode NewGorush's timeout exists to bound (a hung
// send otherwise exhausts the scheduler's errgroup limit permanently).
// The client's Timeout (50ms) is set explicitly, well under the handler's
// 500ms sleep, so the test itself stays fast.
func TestGorushSendTimesOutOnHungServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := *server.Client()
	client.Timeout = 50 * time.Millisecond
	g := NewGorush(server.URL, "", &client)

	n := Notification{
		Tokens:   []string{"tok1"},
		Platform: PlatformAndroid,
		Title:    "Test",
		Message:  "Test message",
	}

	start := time.Now()
	err := g.Send(context.Background(), n)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Send() should have returned an error on timeout")
	}
	if elapsed > 400*time.Millisecond {
		t.Errorf("Send() took %v, want well under the handler's 500ms sleep (timeout not applied?)", elapsed)
	}
}

func TestIsTerminal(t *testing.T) {
	tests := []struct {
		reason   string
		expected bool
	}{
		{"Unregistered", true},
		{"apns: BadDeviceToken", true},
		{"DeviceTokenNotForTopic", true},
		{"ExpiredProviderToken", false},
		{"InternalServerError", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			result := IsTerminal(tt.reason)
			if result != tt.expected {
				t.Errorf("IsTerminal(%q) = %v, want %v", tt.reason, result, tt.expected)
			}
		})
	}
}

// TestNewGorushAppliesDefaultTimeout pins the constructor's timeout
// contract. TestGorushSendTimesOutOnHungServer above cannot: it sets the
// client's Timeout to 50ms explicitly so the test stays fast, which means it
// proves http.Client honors a Timeout -- a stdlib property -- not that
// NewGorush supplies gorushTimeout when the caller's client has none. That
// is the case cmd/sidecar actually hits (it passes http.DefaultClient), and
// deleting the default left the whole suite green.
func TestNewGorushAppliesDefaultTimeout(t *testing.T) {
	t.Parallel()

	if g := NewGorush("http://gorush.test", "", &http.Client{}); g.http.Timeout != gorushTimeout {
		t.Errorf("client without a Timeout: got %v, want the %v default", g.http.Timeout, gorushTimeout)
	}
	if g := NewGorush("http://gorush.test", "", nil); g.http.Timeout != gorushTimeout {
		t.Errorf("nil client: got %v, want the %v default", g.http.Timeout, gorushTimeout)
	}
	if http.DefaultClient.Timeout != 0 {
		t.Errorf("http.DefaultClient.Timeout = %v, want 0; the shared client must never be mutated",
			http.DefaultClient.Timeout)
	}

	// A caller who set their own keeps it, and their client is copied, not
	// modified in place.
	custom := &http.Client{Timeout: 3 * time.Second}
	if g := NewGorush("http://gorush.test", "", custom); g.http.Timeout != 3*time.Second {
		t.Errorf("caller Timeout = %v, want it preserved at 3s", g.http.Timeout)
	}
	if custom.Timeout != 3*time.Second {
		t.Errorf("caller's client was mutated: Timeout = %v, want 3s", custom.Timeout)
	}
}

// TestNewGorushDefaultsScheme pins that a bare host:port -- what Render's
// fromService hostport property yields -- is usable verbatim, while an
// explicit scheme is left alone.
func TestNewGorushDefaultsScheme(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"gorush:8088":        "http://gorush:8088/api/push",
		"http://gorush:8088": "http://gorush:8088/api/push",
		"https://g.example":  "https://g.example/api/push",
		"https://g.example/": "https://g.example/api/push",
	}
	for base, want := range cases {
		if got := NewGorush(base, "", nil).pushURL; got != want {
			t.Errorf("NewGorush(%q).pushURL = %q, want %q", base, got, want)
		}
	}
}

// TestNewGorushTrimsTrailingSlash keeps a trailing slash in an
// operator-supplied SIDECAR_GORUSH_URL from producing a double-slashed
// //api/push.
func TestNewGorushTrimsTrailingSlash(t *testing.T) {
	t.Parallel()

	const want = "http://gorush.test/api/push"
	for _, base := range []string{"http://gorush.test", "http://gorush.test/", "http://gorush.test///"} {
		if got := NewGorush(base, "", nil).pushURL; got != want {
			t.Errorf("NewGorush(%q).pushURL = %q, want %q", base, got, want)
		}
	}
}

// TestGorushSendSetsAPNsTopicForIOSOnly pins the one field APNs token auth
// cannot live without: under .p8 auth Apple requires apns-topic on every
// request and gorush passes it through verbatim from the notification's
// "topic". Android has no such concept, so the field must be absent there
// rather than sent as an empty string.
func TestGorushSendSetsAPNsTopicForIOSOnly(t *testing.T) {
	t.Parallel()

	// want is the decoded "topic" value: a missing key reads back as nil,
	// which is what omitempty must produce for Android (not "").
	cases := []struct {
		name     string
		platform Platform
		want     any
	}{
		{"ios carries topic", PlatformIOS, "org.onebusaway.iphone"},
		{"android omits topic", PlatformAndroid, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, captured := newCaptureServer(t)

			g := NewGorush(server.URL, "org.onebusaway.iphone", server.Client())
			err := g.Send(context.Background(), Notification{
				Tokens: []string{"tok"}, Platform: tc.platform, Message: "hi",
			})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			if got := captured()["topic"]; got != tc.want {
				t.Errorf("topic = %v, want %v (payload %v)", got, tc.want, captured())
			}
		})
	}
}

func TestGorushSendLiveActivityPostsExpectedJSON(t *testing.T) {
	server, captured := newCaptureServer(t)
	g := NewGorush(server.URL, "org.onebusaway.iphone", server.Client())

	ts := time.Date(2026, 1, 9, 18, 0, 0, 0, time.UTC)
	err := g.SendLiveActivity(context.Background(), LiveActivityPush{
		Token:        "la-tok",
		Sandbox:      true,
		Event:        "update",
		ContentState: map[string]any{"arrivals": []any{}},
		Timestamp:    ts,
		StaleDate:    ts.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("SendLiveActivity: %v", err)
	}
	got := captured()
	want := map[string]any{
		"tokens":        []any{"la-tok"},
		"platform":      float64(1),
		"push_type":     "liveactivity",
		"priority":      "high",
		"topic":         "org.onebusaway.iphone.push-type.liveactivity",
		"development":   true,
		"event":         "update",
		"content-state": map[string]any{"arrivals": []any{}},
		"timestamp":     float64(ts.Unix()),
		"stale-date":    float64(ts.Add(10 * time.Minute).Unix()),
	}
	for k, v := range want {
		if !reflect.DeepEqual(got[k], v) {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}
	for _, absent := range []string{"dismissal-date", "message", "title", "data"} {
		if _, ok := got[absent]; ok {
			t.Errorf("%s should be omitted from an update push, got %#v", absent, got[absent])
		}
	}
}

func TestGorushSendLiveActivityEndCarriesDismissalDateOnly(t *testing.T) {
	server, captured := newCaptureServer(t)
	g := NewGorush(server.URL, "org.onebusaway.iphone", server.Client())
	ts := time.Date(2026, 1, 9, 18, 0, 0, 0, time.UTC)
	err := g.SendLiveActivity(context.Background(), LiveActivityPush{
		Token: "la-tok", Event: "end", ContentState: map[string]any{"arrivals": []any{}},
		Timestamp: ts, DismissalDate: ts.Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("SendLiveActivity: %v", err)
	}
	got := captured()
	if got["dismissal-date"] != float64(ts.Add(15*time.Minute).Unix()) {
		t.Errorf("dismissal-date = %#v", got["dismissal-date"])
	}
	if _, ok := got["stale-date"]; ok {
		t.Errorf("stale-date should be omitted on end, got %#v", got["stale-date"])
	}
	if _, ok := got["development"]; ok {
		t.Errorf("development should be omitted when Sandbox is false")
	}
}

func TestGorushSendLiveActivityRejectsEmptyTopicWithoutSending(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	g := NewGorush(server.URL, "", server.Client())
	err := g.SendLiveActivity(context.Background(), LiveActivityPush{
		Token: "la-tok", Event: "update", ContentState: map[string]any{}, Timestamp: time.Unix(1, 0),
	})
	if err == nil {
		t.Fatal("expected error for empty APNs topic")
	}
	if calls.Load() != 0 {
		t.Errorf("gorush was called %d times; an empty topic must not send", calls.Load())
	}
}

func TestGorushSendLiveActivityRejectsZeroTimestamp(t *testing.T) {
	server, _ := newCaptureServer(t)
	g := NewGorush(server.URL, "org.onebusaway.iphone", server.Client())
	err := g.SendLiveActivity(context.Background(), LiveActivityPush{
		Token: "la-tok", Event: "update", ContentState: map[string]any{},
	})
	if err == nil {
		t.Fatal("expected error for zero Timestamp")
	}
}

func TestGorushSendLiveActivityNon2xxIsErrorWithoutBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"echo":"la-tok-SECRET"}`))
	}))
	defer server.Close()
	g := NewGorush(server.URL, "org.onebusaway.iphone", server.Client())
	err := g.SendLiveActivity(context.Background(), LiveActivityPush{
		Token: "la-tok-SECRET", Event: "update", ContentState: map[string]any{}, Timestamp: time.Unix(1, 0),
	})
	if err == nil || !strings.Contains(err.Error(), "status 400") {
		t.Fatalf("err = %v, want status 400", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error leaks response body/token: %v", err)
	}
}

func TestGorushSendBatchPostsNotifIDAndParsesRejections(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("unmarshal: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		captured = req["notifications"].([]any)[0].(map[string]any)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":"ok","counts":3,"logs":[
			{"type":"succeeded-push","platform":"ios","token":"tok-a","message":"Hi","error":""},
			{"type":"failed-push","platform":"ios","token":"tok-b","message":"Hi","error":"BadDeviceToken"},
			{"type":"failed-push","platform":"ios","token":"","message":"Hi","error":"NoToken"},
			{"type":"failed-push","platform":"ios","token":"tok-c","message":"Hi","error":"PayloadTooLarge"}]}`))
	}))
	defer server.Close()

	g := NewGorush(server.URL, "org.example.app", server.Client())
	res, err := g.SendBatch(context.Background(), Notification{
		Tokens: []string{"tok-a", "tok-b", "tok-c"}, Platform: PlatformIOS, Sandbox: true,
		Title: "Route 44", Message: "Detour this weekend",
	}, "alertpush:7")
	if err != nil {
		t.Fatalf("SendBatch: %v", err)
	}
	if got := captured["notif_id"]; got != "alertpush:7" {
		t.Errorf("notif_id = %v, want alertpush:7", got)
	}
	if got := captured["development"]; got != true {
		t.Errorf("development = %v, want true", got)
	}
	if got := captured["topic"]; got != "org.example.app" {
		t.Errorf("topic = %v, want org.example.app", got)
	}
	if _, present := captured["data"]; present {
		t.Errorf("data present in alert push; want none")
	}
	// Only failed-push entries with a token: a succeeded-push row (gorush can
	// log those too) or a token-less row must never become a rejection.
	want := []Rejection{{Token: "tok-b", Reason: "BadDeviceToken"}, {Token: "tok-c", Reason: "PayloadTooLarge"}}
	if !reflect.DeepEqual(res.Rejected, want) {
		t.Errorf("Rejected = %+v, want %+v", res.Rejected, want)
	}
}

func TestGorushSendBatchToleratesEmptyAndNonJSONBodies(t *testing.T) {
	for _, body := range []string{"", "not json", `{"success":"ok"}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		g := NewGorush(server.URL, "", server.Client())
		res, err := g.SendBatch(context.Background(), Notification{Tokens: []string{"t"}, Platform: PlatformAndroid, Message: "m"}, "x")
		server.Close()
		if err != nil {
			t.Errorf("body %q: SendBatch error = %v, want nil (async mode returns no logs)", body, err)
		}
		if len(res.Rejected) != 0 {
			t.Errorf("body %q: Rejected = %v, want empty", body, res.Rejected)
		}
	}
}

func TestGorushSendBatchErrorNeverEchoesBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad","tokens":["SECRET-TOKEN"]}`))
	}))
	defer server.Close()
	g := NewGorush(server.URL, "", server.Client())
	_, err := g.SendBatch(context.Background(), Notification{Tokens: []string{"SECRET-TOKEN"}, Platform: PlatformAndroid, Message: "m"}, "x")
	if err == nil {
		t.Fatal("SendBatch error = nil, want non-nil for 400")
	}
	if strings.Contains(err.Error(), "SECRET-TOKEN") {
		t.Errorf("error %q echoes the response body", err)
	}
}

// TestGorushTransportErrorOmitsURL pins SC-18: a transport failure used to
// wrap net/http's *url.Error, whose text is `Post "http://gorush.internal:8088/api/push": ...`.
// The dispatcher stores that text as the push's last_error and the admin API
// returns it, so every region key holder learned the deployment's internal
// gateway address. The error must keep its cause (errors.Is still works) and
// drop the URL.
func TestGorushTransportErrorOmitsURL(t *testing.T) {
	// A listener that is closed before the request: connection refused.
	server := httptest.NewServer(http.NotFoundHandler())
	base := server.URL
	server.Close()

	g := NewGorush(base+"/secret-path-segment", "com.example.app", http.DefaultClient)
	n := Notification{Tokens: []string{"tok1"}, Platform: PlatformAndroid, Title: "T", Message: "M"}

	_, batchErr := g.SendBatch(context.Background(), n, "alert-push-1")
	sendErr := g.Send(context.Background(), n)
	laErr := g.SendLiveActivity(context.Background(), LiveActivityPush{
		Token: "tok1", Event: "update", Timestamp: time.Unix(1700000000, 0), ContentState: map[string]any{},
	})
	host := strings.TrimPrefix(base, "http://")
	for name, err := range map[string]error{"SendBatch": batchErr, "Send": sendErr, "SendLiveActivity": laErr} {
		if err == nil {
			t.Fatalf("%s against a closed port returned nil", name)
		}
		msg := err.Error()
		if strings.Contains(msg, host) || strings.Contains(msg, "secret-path-segment") || strings.Contains(msg, "/api/push") {
			t.Errorf("%s error leaks the gateway URL: %q", name, msg)
		}
		if !isConnectionRefused(err) || !strings.Contains(msg, "connection refused") {
			t.Errorf("%s error lost its cause: %q", name, msg)
		}
	}
}

// TestGorushStampsNotifIDOnSendAndLiveActivity: an alarm notification's and
// a Live Activity push's own notif_id rides on the request, so gorush's
// feedback for it can find its delivery row; an unset one adds no field.
func TestGorushStampsNotifIDOnSendAndLiveActivity(t *testing.T) {
	server, captured := newCaptureServer(t)
	g := NewGorush(server.URL, "org.onebusaway.iphone", nil)
	ctx := context.Background()

	if err := g.Send(ctx, Notification{Tokens: []string{"t"}, Platform: PlatformIOS, Message: "m", NotifID: "delivery:alarm:x"}); err != nil {
		t.Fatal(err)
	}
	if got := captured()["notif_id"]; got != "delivery:alarm:x" {
		t.Errorf("Send notif_id = %v", got)
	}
	if err := g.Send(ctx, Notification{Tokens: []string{"t"}, Platform: PlatformIOS, Message: "m"}); err != nil {
		t.Fatal(err)
	}
	if _, present := captured()["notif_id"]; present {
		t.Error("an unset notif_id was sent")
	}
	// SendBatch's own notif_id wins over the notification's.
	if _, err := g.SendBatch(ctx, Notification{Tokens: []string{"t"}, Platform: PlatformIOS, Message: "m", NotifID: "inner"}, "outer"); err != nil {
		t.Fatal(err)
	}
	if got := captured()["notif_id"]; got != "outer" {
		t.Errorf("SendBatch notif_id = %v, want outer", got)
	}
	if err := g.SendLiveActivity(ctx, LiveActivityPush{Token: "t", Event: "update", ContentState: map[string]any{},
		Timestamp: time.Unix(1000, 0), NotifID: "delivery:live_activity_update:y"}); err != nil {
		t.Fatal(err)
	}
	if got := captured()["notif_id"]; got != "delivery:live_activity_update:y" {
		t.Errorf("SendLiveActivity notif_id = %v", got)
	}
}

// TestDescribeTransportFailureConnectionRefusedPlatforms pins that a
// connection-refused error classifies as "connection refused" on every
// platform. On Windows a failed dial carries Winsock WSAECONNREFUSED (errno
// 10061), which does not match syscall.ECONNREFUSED there -- syscall's
// ECONNREFUSED on Windows is an invented placeholder, not 10061 -- so
// classification must match 10061 explicitly. The chain mimics net/http's
// *url.Error -> *net.OpError -> *os.SyscallError -> errno wrapping.
func TestDescribeTransportFailureConnectionRefusedPlatforms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"syscall.ECONNREFUSED", syscall.ECONNREFUSED},
		{"Winsock WSAECONNREFUSED (10061)", syscall.Errno(10061)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := &url.Error{
				Op:  "Post",
				URL: "http://gorush.internal:8088/api/push",
				Err: &net.OpError{
					Op:  "dial",
					Net: "tcp",
					Err: &os.SyscallError{Syscall: "connect", Err: tc.cause},
				},
			}
			if got := describeTransportFailure(err); got != "connection refused" {
				t.Errorf("describeTransportFailure(%v) = %q, want %q", err, got, "connection refused")
			}
		})
	}
}

// TestDescribeTransportFailureConnectionResetPlatforms pins that a reset
// classifies as "connection reset" on every platform, including Winsock
// WSAECONNRESET (errno 10054) on Windows.
func TestDescribeTransportFailureConnectionResetPlatforms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"syscall.ECONNRESET", syscall.ECONNRESET},
		{"Winsock WSAECONNRESET (10054)", syscall.Errno(10054)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := &url.Error{
				Op:  "Post",
				URL: "http://gorush.internal:8088/api/push",
				Err: &net.OpError{
					Op:  "read",
					Net: "tcp",
					Err: &os.SyscallError{Syscall: "wsarecv", Err: tc.cause},
				},
			}
			if got := describeTransportFailure(err); got != "connection reset" {
				t.Errorf("describeTransportFailure(%v) = %q, want %q", err, got, "connection reset")
			}
		})
	}
}
