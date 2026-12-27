package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
)

// seedDeliveries records rows in one region at one instant.
func (f *adminFixture) seedDeliveries(t *testing.T, at time.Time, ds ...deliveries.Delivery) {
	t.Helper()
	if err := f.store.Deliveries().Record(context.Background(), ds, at); err != nil {
		t.Fatalf("seed deliveries: %v", err)
	}
}

func delivery(region int64, kind deliveries.Kind, platform deliveries.Platform, status deliveries.Status, msg, suffix string) deliveries.Delivery {
	return deliveries.Delivery{RegionID: region, Kind: kind, Platform: platform, Status: status, ErrorMessage: msg, TokenSuffix: suffix}
}

func instantParam(t time.Time) string { return url.QueryEscape(formatInstant(t)) }

func TestAdminDeliveriesCSVExportsFilteredRowsAcrossPages(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	const matching = 205
	rows := make([]deliveries.Delivery, 0, matching+3)
	for i := range matching {
		rows = append(rows, delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS,
			deliveries.StatusFailed, "-routing failure", fmt.Sprintf("token%03d", i)))
	}
	rows = append(rows,
		delivery(regionTampa, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusFailed, "-routing failure", "foreign"),
		delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformAndroid, deliveries.StatusFailed, "-routing failure", "android"),
		delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusSubmitted, "-routing failure", "submitted"),
	)
	f.seedDeliveries(t, testNow, rows...)
	earlier := testNow.Add(-time.Minute)
	f.seedDeliveries(t, earlier, delivery(regionPuget, deliveries.KindAlarm,
		deliveries.PlatformIOS, deliveries.StatusErrored, "-routing failure", "earlier"))
	f.seedDeliveries(t, testNow.Add(time.Minute), delivery(regionPuget, deliveries.KindAlarm,
		deliveries.PlatformIOS, deliveries.StatusErrored, "-routing failure", "later"))

	request := "/api/admin/v1/regions/1/push_deliveries.csv?status=undelivered&platform=ios&kind=alarm&q=routing&until=" + instantParam(testNow)
	response := f.do(http.MethodGet, request, "")
	got := csvRows(t, response)
	if len(got) != matching+2 {
		t.Fatalf("CSV rows = %d, want %d including header", len(got), matching+2)
	}
	wantHeader := "id,kind,platform,status,error_message,token_suffix,alert_push_id,created_at"
	if strings.Join(got[0], ",") != wantHeader {
		t.Fatalf("CSV header = %v, want %s", got[0], wantHeader)
	}
	for i, row := range got[1 : matching+1] {
		if row[4] != "'-routing failure" || row[5] != fmt.Sprintf("token%03d", matching-1-i) || row[7] != formatInstant(testNow) {
			t.Fatalf("unexpected delivery at row %d: %v", i+1, row)
		}
	}
	last := got[len(got)-1]
	if last[5] != "earlier" || last[7] != formatInstant(earlier) {
		t.Errorf("earliest delivery should be last, got %v", last)
	}
}

func TestAdminDeliveries_SandboxFilterPreservesHistoricalRows(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedDeliveries(t, testNow, delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS,
		deliveries.StatusSubmitted, "", "old-ios"))
	f.seedDeliveries(t, testNow, delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformAndroid,
		deliveries.StatusSubmitted, "", "android"))

	path := "/api/admin/v1/regions/1/push_deliveries"
	unfiltered := array(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	if len(unfiltered) != 2 {
		t.Fatalf("historical rows disappeared from unfiltered view: %v", unfiltered)
	}
	filtered := array(t, f.do(http.MethodGet, path+"?apns_environment=production", ""), http.StatusOK)
	if len(filtered) != 0 {
		t.Errorf("production filter returned deliveries with no known APNs environment: %v", filtered)
	}
	summary := object(t, f.do(http.MethodGet, path+"/summary?apns_environment=sandbox", ""), http.StatusOK)
	overview, _ := summary["overview"].(map[string]any)
	if got := num(t, overview, "attempts"); got != 0 {
		t.Errorf("sandbox summary counted %v historical or Android deliveries", got)
	}
	for _, endpoint := range []string{path, path + "/summary"} {
		if rec := f.do(http.MethodGet, endpoint+"?apns_environment=unknown", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s with invalid APNs environment returned %d, want 400", endpoint, rec.Code)
		}
	}
}

func TestAdminDeliveries_SeparatesAPNSEnvironments(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	production := delivery(regionPuget, deliveries.KindLiveActivityUpdate, deliveries.PlatformIOS,
		deliveries.StatusSubmitted, "", "production")
	production.APNSEnvironment = deliveries.APNSProduction
	sandbox := delivery(regionPuget, deliveries.KindLiveActivityUpdate, deliveries.PlatformIOS,
		deliveries.StatusFailed, "BadDeviceToken", "sandbox")
	sandbox.APNSEnvironment = deliveries.APNSSandbox
	foreign := sandbox
	foreign.RegionID = regionTampa
	f.seedDeliveries(t, testNow, production, sandbox, foreign)

	path := "/api/admin/v1/regions/1/push_deliveries"
	for _, tc := range []struct {
		env     string
		reasons []map[string]any
	}{
		{env: "production", reasons: []map[string]any{}},
		{env: "sandbox", reasons: []map[string]any{{"reason": "BadDeviceToken", "count": float64(1)}}},
	} {
		query := "?apns_environment=" + tc.env
		response := f.do(http.MethodGet, path+query, "")
		rows := array(t, response, http.StatusOK)
		if len(rows) != 1 || rows[0]["apns_environment"] != tc.env || rows[0]["token_suffix"] != tc.env {
			t.Fatalf("%s deliveries = %v, want only the %s attempt", tc.env, rows, tc.env)
		}
		if count := totalCount(t, response.Header()); count != 1 {
			t.Errorf("%s total = %d, want 1", tc.env, count)
		}
		exported := csvRows(t, f.do(http.MethodGet, path+".csv"+query, ""))
		if len(exported) != 2 || exported[1][5] != tc.env {
			t.Errorf("%s export = %v, want one %s delivery", tc.env, exported, tc.env)
		}
		summary := object(t, f.do(http.MethodGet, path+"/summary"+query, ""), http.StatusOK)
		overview, _ := summary["overview"].(map[string]any)
		if attempts := num(t, overview, "attempts"); attempts != 1 {
			t.Errorf("%s attempt count = %v, want 1", tc.env, attempts)
		}
		for _, kind := range []string{"top_failure_reasons", "live_activity_failure_reasons"} {
			reasons := objectsOf(t, summary[kind])
			if !reflect.DeepEqual(reasons, tc.reasons) {
				t.Errorf("%s %s = %v, want %v", tc.env, kind, reasons, tc.reasons)
			}
		}
	}
}

func TestAdminDeliveries_Summary(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	since := testNow.Add(-15 * time.Minute)
	f.seedDeliveries(t, since,
		delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusSubmitted, "", "a"),
		delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusSubmitted, "", "b"),
		delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformAndroid, deliveries.StatusFailed, "BadDeviceToken", "c"))
	f.seedDeliveries(t, since.Add(10*time.Minute),
		delivery(regionPuget, deliveries.KindLiveActivityUpdate, deliveries.PlatformIOS, deliveries.StatusErrored, "", "d"),
		delivery(regionPuget, deliveries.KindAlert, deliveries.PlatformIOS, deliveries.StatusSubmitted, "", "e"))
	f.seedDeliveries(t, since, delivery(regionTampa, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusFailed, "Foreign", "z"))

	path := fmt.Sprintf("/api/admin/v1/regions/1/push_deliveries/summary?since=%s&until=%s&step_seconds=300",
		instantParam(since), instantParam(testNow))
	body := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	assertKeys(t, "summary", body, []string{"overview", "platforms", "kinds", "throughput", "platform_series",
		"kind_series", "top_failure_reasons", "live_activity_failure_reasons"})

	overview, _ := body["overview"].(map[string]any)
	if overview["delivered"] != float64(3) || overview["failed"] != float64(2) || overview["attempts"] != float64(5) || overview["success_rate"] != 0.6 {
		t.Errorf("overview = %v", overview)
	}
	platforms := objectsOf(t, body["platforms"])
	if len(platforms) != 2 || platforms[0]["platform"] != "ios" || platforms[0]["delivered"] != float64(3) || platforms[0]["failed"] != float64(1) ||
		platforms[1]["platform"] != "android" || platforms[1]["failed"] != float64(1) {
		t.Errorf("platforms = %v", platforms)
	}
	kinds := objectsOf(t, body["kinds"])
	if len(kinds) != 3 || kinds[0]["kind"] != "alarm" || kinds[1]["kind"] != "live_activity_update" || kinds[2]["kind"] != "alert" {
		t.Errorf("kinds = %v", kinds)
	}
	throughput := objectsOf(t, body["throughput"])
	if len(throughput) != 4 {
		t.Fatalf("throughput has %d buckets, want 4 (15 minutes of 5-minute buckets, inclusive)", len(throughput))
	}
	assertKeys(t, "throughput point", throughput[0], []string{"t", "count", "delivered", "failed"})
	if throughput[0]["t"] != formatInstant(since) || throughput[0]["count"] != float64(3) || throughput[1]["count"] != float64(0) ||
		throughput[2]["count"] != float64(2) || throughput[2]["failed"] != float64(1) {
		t.Errorf("throughput = %v", throughput)
	}
	series, _ := body["platform_series"].(map[string]any)
	ios := objectsOf(t, series["ios"])
	if len(series) != 2 || len(ios) != 4 || ios[0]["count"] != float64(2) {
		t.Errorf("platform_series = %v", series)
	}
	assertKeys(t, "series point", ios[0], []string{"t", "count"})
	kindSeries, _ := body["kind_series"].(map[string]any)
	if len(kindSeries) != 3 || len(objectsOf(t, kindSeries["alert"])) != 4 {
		t.Errorf("kind_series = %v", kindSeries)
	}
	reasons := objectsOf(t, body["top_failure_reasons"])
	if len(reasons) != 2 || reasons[0]["reason"] != "BadDeviceToken" || reasons[1]["reason"] != "errored" {
		t.Errorf("top_failure_reasons = %v", reasons)
	}
	live := objectsOf(t, body["live_activity_failure_reasons"])
	if len(live) != 1 || live[0]["reason"] != "errored" || live[0]["count"] != float64(1) {
		t.Errorf("live_activity_failure_reasons = %v", live)
	}
}

func TestAdminDeliveries_SummaryDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedDeliveries(t, testNow.Add(-time.Hour), delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusSubmitted, "", "a"))
	f.seedDeliveries(t, testNow.Add(-25*time.Hour), delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusSubmitted, "", "b"))
	body := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries/summary", ""), http.StatusOK)
	if o, _ := body["overview"].(map[string]any); o["attempts"] != float64(1) || o["success_rate"] != float64(1) {
		t.Errorf("default (last 24h) overview = %v", o)
	}
	if n := len(objectsOf(t, body["throughput"])); n != 289 {
		t.Errorf("default throughput = %d buckets, want 289 (24h of 5-minute buckets, inclusive)", n)
	}
	empty := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/0/push_deliveries/summary", ""), http.StatusOK)
	if o, _ := empty["overview"].(map[string]any); o["success_rate"] != nil || o["attempts"] != float64(0) {
		t.Errorf("empty overview = %v, want zero attempts and a null success_rate", o)
	}

	for name, q := range map[string]string{
		"naive since":         "since=2026-08-11T00:00:00",
		"until before since":  fmt.Sprintf("since=%s&until=%s", instantParam(testNow), instantParam(testNow.Add(-time.Hour))),
		"zero step":           "step_seconds=0",
		"non-numeric step":    "step_seconds=five",
		"too many buckets":    "step_seconds=1",
		"window beyond 31d":   fmt.Sprintf("since=%s&step_seconds=86400", instantParam(testNow.Add(-40*24*time.Hour))),
		"until without since": fmt.Sprintf("until=%s&since=bogus", instantParam(testNow)),
	} {
		if rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries/summary?"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400; body = %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestAdminDeliveries_FailureLog(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	pushAlert := f.seedPublishedAlert(t, regionPuget, true)
	f.seedRegistration(t, regionPuget, "tok", true)
	push := object(t, f.do(http.MethodPost, alertPath(regionPuget, pushAlert, "/pushes"), `{"audience":"test"}`), http.StatusAccepted)
	pushID := jsonID(t, push)

	f.seedDeliveries(t, testNow.Add(-3*time.Minute),
		delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusSubmitted, "", "ok000001"))
	f.seedDeliveries(t, testNow.Add(-2*time.Minute),
		delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusFailed, "BadDeviceToken", "bad00002"))
	alertRow := delivery(regionPuget, deliveries.KindAlert, deliveries.PlatformAndroid, deliveries.StatusErrored, "push: gorush request failed: timed out", "err00003")
	alertRow.AlertPushID, alertRow.TokenHash = &pushID, deliveries.TokenHash("secret-token-never-on-the-wire")
	f.seedDeliveries(t, testNow.Add(-time.Minute), alertRow)
	f.seedDeliveries(t, testNow, delivery(regionTampa, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusFailed, "Foreign", "for00004"))

	rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries?status=undelivered&limit=25&offset=0", "")
	items := array(t, rec, http.StatusOK)
	if len(items) != 2 || totalCount(t, rec.Header()) != 2 {
		t.Fatalf("undelivered = %v (total %s), want 2", items, rec.Header().Get(totalCountHeader))
	}
	assertKeys(t, "delivery", items[0], []string{"id", "kind", "platform", "status", "error_message", "token_suffix", "alert_push_id", "created_at"})
	if items[0]["token_suffix"] != "err00003" || items[0]["alert_push_id"] != float64(pushID) || items[0]["kind"] != "alert" ||
		items[0]["status"] != "errored" || items[0]["created_at"] != formatInstant(testNow.Add(-time.Minute)) {
		t.Errorf("newest = %v", items[0])
	}
	if items[1]["token_suffix"] != "bad00002" || items[1]["alert_push_id"] != nil || items[1]["error_message"] != "BadDeviceToken" {
		t.Errorf("second = %v", items[1])
	}
	if strings.Contains(rec.Body.String(), deliveries.TokenHash("secret-token-never-on-the-wire")) {
		t.Error("the feedback token hash reached the wire")
	}

	for q, want := range map[string][]string{
		"":                                 {"err00003", "bad00002", "ok000001"},
		"?status=submitted":                {"ok000001"},
		"?status=undelivered&platform=ios": {"bad00002"},
		"?kind=alert":                      {"err00003"},
		"?q=TIMED":                         {"err00003"},
		"?q=bad000":                        {"bad00002"},
		"?limit=1&offset=1":                {"bad00002"},
		"?since=" + instantParam(testNow.Add(-90*time.Second)): {"err00003"},
	} {
		rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries"+q, "")
		var got []string
		for _, it := range array(t, rec, http.StatusOK) {
			got = append(got, it["token_suffix"].(string))
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%q = %v, want %v", q, got, want)
		}
	}
	if got := totalCount(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries?limit=1", "").Header()); got != 3 {
		t.Errorf("X-Total-Count with limit=1 = %d, want 3", got)
	}

	for _, q := range []string{"status=lost", "platform=windows", "kind=sms", "offset=-1", "cursor=1", "since=yesterday"} {
		if rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries?"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, rec.Code)
		}
	}
}

// TestAdminDeliveries_SummaryStepBounds: step_seconds that would overflow a
// duration (2^55, max int64) or exceed the longest window is a 400, never a
// panic or a 500, and the bucket cap counts the epoch-aligned buckets the
// response would actually carry: 2000 is accepted, 2001 refused.
func TestAdminDeliveries_SummaryStepBounds(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	for _, step := range []string{"36028797018963968", "9223372036854775807", "9223372036", "2764801"} {
		if rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries/summary?step_seconds="+step, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("step_seconds=%s: status = %d, want 400; body = %s", step, rec.Code, rec.Body.String())
		}
	}
	// since sits 1s past a 60s boundary, so the aligned series has one more
	// bucket than the window divided by the step suggests.
	since := time.Unix(testNow.Unix()/60*60-1999*60+1, 0).UTC()
	until := time.Unix(testNow.Unix()/60*60, 0).UTC()
	ok := fmt.Sprintf("/api/admin/v1/regions/1/push_deliveries/summary?since=%s&until=%s&step_seconds=60", instantParam(since), instantParam(until))
	body := object(t, f.do(http.MethodGet, ok, ""), http.StatusOK)
	if n := len(objectsOf(t, body["throughput"])); n != 2000 {
		t.Fatalf("throughput = %d buckets, want 2000", n)
	}
	over := fmt.Sprintf("/api/admin/v1/regions/1/push_deliveries/summary?since=%s&until=%s&step_seconds=60", instantParam(since.Add(-time.Minute)), instantParam(until))
	if rec := f.do(http.MethodGet, over, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("2001 aligned buckets: status = %d, want 400", rec.Code)
	}
}
