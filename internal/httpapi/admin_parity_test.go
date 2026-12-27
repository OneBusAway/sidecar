package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/pushreg"
)

// The admin-parity reads OBACloud's push console, test-device modal and
// survey responses index consume: offset paging with an X-Total-Count total
// on the lists that page, and the Live Activity snapshot. None of them ever
// puts a device push token on the wire.

// totalCount reads X-Total-Count, failing the test when it is absent or not
// an integer.
func totalCount(t *testing.T, header http.Header) int64 {
	t.Helper()
	raw := header.Get(totalCountHeader)
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("%s = %q, want an integer", totalCountHeader, raw)
	}
	return n
}

// idsIn projects a decoded list down to its ids, in order.
func idsIn(t *testing.T, items []map[string]any) []int64 {
	t.Helper()
	out := make([]int64, 0, len(items))
	for _, it := range items {
		out = append(out, jsonID(t, it))
	}
	return out
}

// seedLiveActivity registers one Live Activity in a region straight through
// the store, created at the given instant.
func (f *adminFixture) seedLiveActivity(t *testing.T, regionID int64, name string, created time.Time, mutate func(*liveactivities.NewLiveActivity)) liveactivities.LiveActivity {
	t.Helper()
	in := liveactivities.NewLiveActivity{
		RegionID: regionID, Token: "la-token-" + name, ExpiresAt: testNow.Add(time.Hour),
		ActivityID: "la-activity-" + name, PushToken: "la-push-secret-" + name, APNSSandbox: true,
		StopID: "1_570", RouteShortName: "8", TripHeadsign: "Seattle Center",
	}
	if mutate != nil {
		mutate(&in)
	}
	la, err := f.store.LiveActivities().Upsert(context.Background(), in, created)
	if err != nil {
		t.Fatalf("seed live activity %s: %v", name, err)
	}
	return la
}

func TestAdminLiveActivities_SnapshotAndItems(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	ctx := context.Background()

	// Never pushed, sandbox: stale.
	stale := f.seedLiveActivity(t, regionPuget, "stale", testNow.Add(-3*time.Hour), nil)
	// Pushed 30s ago, production, failing.
	fresh := f.seedLiveActivity(t, regionPuget, "fresh", testNow.Add(-2*time.Hour), func(in *liveactivities.NewLiveActivity) {
		in.APNSSandbox = false
	})
	if _, err := f.store.LiveActivities().RecordPush(ctx, fresh.ID, fresh.Revision, liveactivities.EmptyContentState(), testNow.Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.LiveActivities().RecordFailure(ctx, fresh.ID, fresh.Revision); err != nil {
		t.Fatal(err)
	}
	// Pushed 3 minutes ago: past the 2-minute stale threshold.
	late := f.seedLiveActivity(t, regionPuget, "late", testNow.Add(-time.Hour), nil)
	if _, err := f.store.LiveActivities().RecordPush(ctx, late.ID, late.Revision, liveactivities.EmptyContentState(), testNow.Add(-3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Expired, and another region's: in neither the summary nor the items.
	f.seedLiveActivity(t, regionPuget, "expired", testNow.Add(-time.Minute), func(in *liveactivities.NewLiveActivity) { in.ExpiresAt = testNow })
	f.seedLiveActivity(t, regionTampa, "foreign", testNow, nil)

	rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/live_activities", "")
	body := object(t, rec, http.StatusOK)
	assertKeys(t, "live activities", body, []string{"summary", "items"})
	summary, _ := body["summary"].(map[string]any)
	assertKeys(t, "summary", summary, []string{"active", "stale", "failing", "sandbox", "production"})
	want := map[string]float64{"active": 3, "stale": 2, "failing": 1, "sandbox": 2, "production": 1}
	for k, v := range want {
		if summary[k] != v {
			t.Errorf("summary.%s = %v, want %v", k, summary[k], v)
		}
	}
	if got := totalCount(t, rec.Header()); got != 3 {
		t.Errorf("X-Total-Count = %d, want 3", got)
	}
	items := objectsOf(t, body["items"])
	if got := idsIn(t, items); fmt.Sprint(got) != fmt.Sprint([]int64{late.ID, fresh.ID, stale.ID}) {
		t.Fatalf("items = %v, want newest created first [%d %d %d]", got, late.ID, fresh.ID, stale.ID)
	}
	assertKeys(t, "live activity", items[1], []string{
		"id", "route_short_name", "trip_headsign", "stop_id", "last_pushed_at",
		"consecutive_failures", "apns_sandbox", "expires_at", "created_at",
	})
	if items[1]["route_short_name"] != "8" || items[1]["trip_headsign"] != "Seattle Center" || items[1]["stop_id"] != "1_570" ||
		items[1]["consecutive_failures"] != float64(1) || items[1]["apns_sandbox"] != false ||
		items[1]["last_pushed_at"] != formatInstant(testNow.Add(-30*time.Second)) ||
		items[1]["expires_at"] != formatInstant(testNow.Add(time.Hour)) ||
		items[1]["created_at"] != formatInstant(testNow.Add(-2*time.Hour)) {
		t.Errorf("fresh item = %v", items[1])
	}
	if items[2]["last_pushed_at"] != nil {
		t.Errorf("never-pushed item last_pushed_at = %v, want null", items[2]["last_pushed_at"])
	}
	for _, secret := range []string{"la-push-secret-", "la-activity-", "la-token-"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("response leaks %q: %s", secret, rec.Body.String())
		}
	}

	// Offset paging: the summary still covers every active row.
	rec = f.do(http.MethodGet, "/api/admin/v1/regions/1/live_activities?limit=1&offset=1", "")
	body = object(t, rec, http.StatusOK)
	if got := idsIn(t, objectsOf(t, body["items"])); fmt.Sprint(got) != fmt.Sprint([]int64{fresh.ID}) {
		t.Errorf("limit=1&offset=1 items = %v, want [%d]", got, fresh.ID)
	}
	if s, _ := body["summary"].(map[string]any); s["active"] != float64(3) {
		t.Errorf("paged summary.active = %v, want 3", s["active"])
	}
	if got := totalCount(t, rec.Header()); got != 3 {
		t.Errorf("paged X-Total-Count = %d, want 3", got)
	}
}

func TestAdminLiveActivities_DefaultLimitAndEmpty(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	empty := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/live_activities", ""), http.StatusOK)
	if items := objectsOf(t, empty["items"]); len(items) != 0 {
		t.Fatalf("empty region items = %v", items)
	}
	for i := range 26 {
		f.seedLiveActivity(t, regionPuget, strconv.Itoa(i), testNow.Add(-time.Duration(i)*time.Minute), nil)
	}
	body := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/live_activities", ""), http.StatusOK)
	if items := objectsOf(t, body["items"]); len(items) != 25 {
		t.Errorf("default page = %d items, want 25", len(items))
	}
	body = object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/live_activities?limit=500", ""), http.StatusOK)
	if items := objectsOf(t, body["items"]); len(items) != 26 {
		t.Errorf("limit=500 (clamped to 200) = %d items, want all 26", len(items))
	}
}

func TestAdminTestDevices_List(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	ctx := context.Background()
	desc, locale := "Aaron's iPhone", "es-MX"
	yes := true
	for i, reg := range []struct {
		token, os string
		seen      time.Duration
		sandbox   bool
	}{
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaold11111", pushreg.OSIOS, -2 * time.Hour, true},
		{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbnew22222", pushreg.OSAndroid, 0, false},
	} {
		if err := f.store.PushRegs().Upsert(ctx, pushreg.Upsert{
			RegionID: regionPuget, Token: reg.token, OperatingSystem: reg.os, APNSSandbox: reg.sandbox,
			TestDevice: &yes, Description: &desc, Locale: &locale,
		}, testNow.Add(reg.seen)); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	f.seedRegistration(t, regionPuget, "rider-token-not-a-test-device", false)
	f.seedRegistration(t, regionTampa, "foreign-test-device-token", true)

	rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_registrations?test_device=true&limit=100", "")
	items := array(t, rec, http.StatusOK)
	if len(items) != 2 {
		t.Fatalf("items = %v, want the two test devices", items)
	}
	if got := totalCount(t, rec.Header()); got != 2 {
		t.Errorf("X-Total-Count = %d, want 2", got)
	}
	assertKeys(t, "test device", items[0], []string{
		"id", "platform", "description", "locale", "apns_sandbox", "last_seen_at", "created_at", "token_suffix",
	})
	if items[0]["token_suffix"] != "new22222" || items[0]["platform"] != "android" || items[0]["last_seen_at"] != formatInstant(testNow) {
		t.Errorf("first (most recently seen) = %v", items[0])
	}
	if items[1]["token_suffix"] != "old11111" || items[1]["platform"] != "ios" || items[1]["apns_sandbox"] != true ||
		items[1]["description"] != desc || items[1]["locale"] != locale {
		t.Errorf("second = %v", items[1])
	}
	for _, leak := range []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb", "rider-token", "foreign-test"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("response leaks %q: %s", leak, rec.Body.String())
		}
	}

	rec = f.do(http.MethodGet, "/api/admin/v1/regions/1/push_registrations?test_device=true&limit=1&offset=1", "")
	if items := array(t, rec, http.StatusOK); len(items) != 1 || items[0]["token_suffix"] != "old11111" {
		t.Errorf("offset page = %v", items)
	}

	for _, q := range []string{"", "?test_device=false", "?test_device=yes"} {
		if rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_registrations"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, want 400 (only the test-device list exists)", q, rec.Code)
		}
	}
}

// TestTokenSuffix pins the one identification a token gets on the wire:
// the last eight characters, and never the whole of a short token.
func TestTokenSuffix(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"0123456789abcdef": "89abcdef",
		"123456789":        "23456789",
		"12345678":         "5678",
		"abc":              "c",
		"":                 "",
	} {
		if got := tokenSuffix(in); got != want {
			t.Errorf("tokenSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAdminResponses_OffsetAndTotal(t *testing.T) {
	t.Parallel()
	f := listFixture(t, 10)
	surveyID := f.seedSurveyWithResponses(t, regionPuget, []string{"a", "b", "c"})
	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/responses", surveyID)
	all := array(t, f.do(http.MethodGet, path, ""), http.StatusOK)

	rec := f.do(http.MethodGet, path+"?limit=2&offset=1", "")
	page := array(t, rec, http.StatusOK)
	if fmt.Sprint(idsIn(t, page)) != fmt.Sprint(idsIn(t, all[1:])) {
		t.Errorf("offset page = %v, want %v", idsIn(t, page), idsIn(t, all[1:]))
	}
	if got := totalCount(t, rec.Header()); got != 3 {
		t.Errorf("X-Total-Count = %d, want 3", got)
	}
	if rec.Header().Get(nextCursorHeader) != "" || rec.Header().Get(truncatedHeader) != "" {
		t.Errorf("offset mode set cursor headers: %v", rec.Header())
	}
	// The total is on the cursor-mode list too.
	if got := totalCount(t, f.do(http.MethodGet, path+"?limit=1", "").Header()); got != 3 {
		t.Errorf("cursor-mode X-Total-Count = %d, want 3", got)
	}
}

func TestAdminAlarms_OffsetTotalAndOrder(t *testing.T) {
	t.Parallel()
	f := listFixture(t, 10)
	var ids []int64
	for i := range 3 {
		a, err := f.store.Alarms().Create(context.Background(), alarms.NewAlarm{
			RegionID: regionPuget, Token: fmt.Sprintf("order-%d", i), APIVersion: 2, UserPushID: "push",
			OperatingSystem: "ios", StopID: "1_570", TripID: "1_1", SecondsBefore: 600, Message: "m",
		}, 0, testNow.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	f.seedAlarm(t, regionTampa, "foreign", "push")
	const path = "/api/admin/v1/regions/1/alarms"

	rec := f.do(http.MethodGet, path+"?limit=25&order=desc", "")
	if got := idsIn(t, array(t, rec, http.StatusOK)); fmt.Sprint(got) != fmt.Sprint([]int64{ids[2], ids[1], ids[0]}) {
		t.Errorf("order=desc = %v, want newest first", got)
	}
	if got := totalCount(t, rec.Header()); got != 3 {
		t.Errorf("X-Total-Count = %d, want 3", got)
	}
	if got := idsIn(t, array(t, f.do(http.MethodGet, path+"?limit=1&offset=1&order=desc", ""), http.StatusOK)); fmt.Sprint(got) != fmt.Sprint([]int64{ids[1]}) {
		t.Errorf("order=desc offset page = %v, want [%d]", got, ids[1])
	}
	if got := idsIn(t, array(t, f.do(http.MethodGet, path+"?limit=2&offset=1", ""), http.StatusOK)); fmt.Sprint(got) != fmt.Sprint(ids[1:]) {
		t.Errorf("default-order offset page = %v, want %v", got, ids[1:])
	}
	rec = f.do(http.MethodGet, path, "")
	if got := idsIn(t, array(t, rec, http.StatusOK)); fmt.Sprint(got) != fmt.Sprint(ids) {
		t.Errorf("unpaged list = %v, want %v (unchanged: oldest first)", got, ids)
	}
	if got := totalCount(t, rec.Header()); got != 3 {
		t.Errorf("unpaged X-Total-Count = %d, want 3", got)
	}
	for _, q := range []string{"order=sideways", "order=desc&cursor=1"} {
		if rec := f.do(http.MethodGet, path+"?"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, rec.Code)
		}
	}
}

func TestAdminPushes_RegionList(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedRegistration(t, regionPuget, "tok-1", true)
	f.seedRegistration(t, regionTampa, "tok-2", true)
	first := f.seedPublishedAlert(t, regionPuget, true)
	second := f.seedPublishedAlert(t, regionPuget, true)
	foreign := f.seedPublishedAlert(t, regionTampa, true)
	var pushIDs []int64
	for _, id := range []int64{first, second} {
		p := object(t, f.do(http.MethodPost, alertPath(regionPuget, id, "/pushes"), `{"audience":"test"}`), http.StatusAccepted)
		pushIDs = append(pushIDs, jsonID(t, p))
	}
	object(t, f.do(http.MethodPost, alertPath(regionTampa, foreign, "/pushes"), `{"audience":"test"}`), http.StatusAccepted)

	rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/pushes", "")
	items := array(t, rec, http.StatusOK)
	if got := idsIn(t, items); fmt.Sprint(got) != fmt.Sprint([]int64{pushIDs[1], pushIDs[0]}) {
		t.Fatalf("pushes = %v, want newest first %v", got, []int64{pushIDs[1], pushIDs[0]})
	}
	if got := totalCount(t, rec.Header()); got != 2 {
		t.Errorf("X-Total-Count = %d, want 2", got)
	}
	single := array(t, f.do(http.MethodGet, alertPath(regionPuget, second, "/pushes"), ""), http.StatusOK)
	assertKeys(t, "region push", items[0], keysOf(single[0]))
	if items[0]["alert_id"] != float64(second) {
		t.Errorf("alert_id = %v, want %d", items[0]["alert_id"], second)
	}
	if got := idsIn(t, array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/pushes?limit=1&offset=1", ""), http.StatusOK)); fmt.Sprint(got) != fmt.Sprint(pushIDs[:1]) {
		t.Errorf("offset page = %v, want %v", got, pushIDs[:1])
	}
}

func TestAdminPushes_RegionListDefaultLimit(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedRegistration(t, regionPuget, "tok-1", true)
	for range 11 {
		id := f.seedPublishedAlert(t, regionPuget, true)
		object(t, f.do(http.MethodPost, alertPath(regionPuget, id, "/pushes"), `{"audience":"test"}`), http.StatusAccepted)
	}
	rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/pushes", "")
	if items := array(t, rec, http.StatusOK); len(items) != 10 {
		t.Errorf("default page = %d, want 10", len(items))
	}
	if got := totalCount(t, rec.Header()); got != 11 {
		t.Errorf("X-Total-Count = %d, want 11", got)
	}
}

// TestAdminOffsetLists_RejectBadParams: offset is a non-negative integer and
// never combines with cursor, on every list that takes it.
func TestAdminOffsetLists_RejectBadParams(t *testing.T) {
	t.Parallel()
	f := listFixture(t, 10)
	surveyID := f.seedSurveyWithResponses(t, regionPuget, []string{"a"})
	for _, base := range []string{
		"/api/admin/v1/regions/1/alarms?",
		fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/responses?", surveyID),
		"/api/admin/v1/regions/1/live_activities?",
		"/api/admin/v1/regions/1/push_registrations?test_device=true&",
		"/api/admin/v1/regions/1/pushes?",
	} {
		for _, q := range []string{"offset=-1", "offset=abc", "offset=0&cursor=1", "limit=0", "limit=x"} {
			if rec := f.do(http.MethodGet, base+q, ""); rec.Code != http.StatusBadRequest {
				t.Errorf("%s%s: status = %d, want 400; body = %s", base, q, rec.Code, rec.Body.String())
			}
		}
	}
}

// objectsOf decodes a JSON array of objects already unmarshalled into any.
func objectsOf(t *testing.T, v any) []map[string]any {
	t.Helper()
	raw, ok := v.([]any)
	if !ok {
		t.Fatalf("value = %v (%T), want an array", v, v)
	}
	out := make([]map[string]any, len(raw))
	for i, item := range raw {
		obj, isObj := item.(map[string]any)
		if !isObj {
			t.Fatalf("[%d] = %v, want an object", i, item)
		}
		out[i] = obj
	}
	return out
}

// keysOf lists a decoded object's keys.
func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
