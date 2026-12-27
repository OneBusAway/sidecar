package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alarms"
)

// seedAlarmServiceDate is the epoch-millisecond ServiceDate every seedAlarm
// call writes, so tests asserting the field passes through unchanged have a
// fixed value to compare against.
const seedAlarmServiceDate = int64(1754809200000)

// seedAlarm writes an alarm straight to the store. These tests are about the
// admin read routes, so authoring goes through the repository rather than
// through the rider-facing v1/v2 endpoints, whose own tests already cover
// creation.
func (f *adminFixture) seedAlarm(t *testing.T, regionID int64, token, userPushID string) int64 {
	t.Helper()
	a, err := f.store.Alarms().Create(context.Background(), alarms.NewAlarm{
		RegionID: regionID, Token: token, APIVersion: 2, UserPushID: userPushID,
		OperatingSystem: "ios", StopID: "1_570", TripID: "1_604370",
		ServiceDate: seedAlarmServiceDate, VehicleID: "1_4361",
		SecondsBefore: 600, Message: "The 44 to Ballard leaves in 10 minutes",
	}, 0, testNow)
	if err != nil {
		t.Fatalf("seed alarm in region %d: %v", regionID, err)
	}
	return a.ID
}

func TestAdminAlarms_QueueSummary(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	ctx := t.Context()
	f.seedAlarm(t, regionPuget, "ready", "device-a")
	for _, example := range []struct {
		token  string
		offset time.Duration
	}{
		{token: "boundary", offset: 0},
		{token: "next", offset: 5 * time.Minute},
		{token: "later", offset: 15 * time.Minute},
	} {
		id := f.seedAlarm(t, regionPuget, example.token, "device-"+example.token)
		if err := f.store.Alarms().Defer(ctx, id, testNow.Add(example.offset)); err != nil {
			t.Fatal(err)
		}
		if example.token == "later" {
			if _, err := f.store.Alarms().RecordFailure(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.seedAlarm(t, regionTampa, "outside", "device-foreign")

	const path = "/api/admin/v1/regions/1/alarms/summary"
	got := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	if got["total"] != float64(4) || got["due"] != float64(2) ||
		got["deferred"] != float64(2) || got["failing"] != float64(1) ||
		got["next_deferred_check_at"] != formatInstant(testNow.Add(5*time.Minute)) {
		t.Errorf("queue summary = %v, want 4 total, 2 due, 2 deferred, 1 failing and next check in five minutes", got)
	}
}

func TestAdminAlarms_QueueSummaryEmpty(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedAlarm(t, regionTampa, "outside", "device-foreign")

	const path = "/api/admin/v1/regions/1/alarms/summary"
	got := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	for _, key := range []string{"total", "due", "deferred", "failing"} {
		if got[key] != float64(0) {
			t.Errorf("%s = %v, want 0", key, got[key])
		}
	}
	if next, exists := got["next_deferred_check_at"]; !exists || next != nil {
		t.Errorf("next_deferred_check_at = %v, want explicit null", next)
	}
}

func TestAdminAlarms_IncludeSchedule(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	f.seedAlarm(t, regionPuget, "immediate", "device-ready")
	id := f.seedAlarm(t, regionPuget, "deferred", "device-later")
	next := testNow.Add(5 * time.Minute)
	if err := f.store.Alarms().Defer(t.Context(), id, next); err != nil {
		t.Fatal(err)
	}

	const path = "/api/admin/v1/regions/1/alarms"
	list := array(t, f.do(http.MethodGet, path+"?include=schedule", ""), http.StatusOK)
	if len(list) != 2 {
		t.Fatalf("alarm list = %v, want two alarms", list)
	}
	assertAlarmSchedule(t, list[0], true, nil)
	assertAlarmSchedule(t, list[1], false, formatInstant(next))

	detail := object(t, f.do(http.MethodGet, fmt.Sprintf("%s/%d?include=schedule", path, id), ""), http.StatusOK)
	assertAlarmSchedule(t, detail, false, formatInstant(next))
	for _, alarm := range array(t, f.do(http.MethodGet, path, ""), http.StatusOK) {
		if _, ok := alarm["schedule"]; ok {
			t.Errorf("alarm without include=schedule exposed the schedule: %v", alarm)
		}
	}
}

func assertAlarmSchedule(t *testing.T, alarm map[string]any, due bool, checkAfter any) {
	t.Helper()
	schedule, ok := alarm["schedule"].(map[string]any)
	if !ok {
		t.Fatalf("alarm = %v, want a schedule object", alarm)
	}
	assertKeys(t, "alarm schedule", schedule, []string{"due", "check_after"})
	if schedule["due"] != due || schedule["check_after"] != checkAfter {
		t.Errorf("schedule = %v, want due %v and check_after %v", schedule, due, checkAfter)
	}
}

// TestAdminAlarms_OmitsPushCredentials is the whole reason this route has a
// hand-written wire shape rather than marshalling alarms.Alarm: token and
// user_push_id are push credentials, not UI data, and a struct that grew a
// field by default would ship them.
func TestAdminAlarms_OmitsPushCredentials(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	id := f.seedAlarm(t, regionPuget, "secret-token", "secret-user-push-id")

	for _, target := range []string{
		"/api/admin/v1/regions/1/alarms",
		fmt.Sprintf("/api/admin/v1/regions/1/alarms/%d", id),
	} {
		rec := f.do(http.MethodGet, target, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200; body = %s", target, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, secret := range []string{"secret-token", "secret-user-push-id", "\"token\"", "user_push_id"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s leaked %q:\n%s", target, secret, body)
			}
		}
	}

	one := object(t, f.do(http.MethodGet, fmt.Sprintf("/api/admin/v1/regions/1/alarms/%d", id), ""), http.StatusOK)
	assertKeys(t, "alarm", one, []string{
		"id", "api_version", "operating_system", "stop_id", "trip_id", "service_date",
		"vehicle_id", "stop_sequence", "seconds_before", "message", "failure_count", "created_at",
	})
	// service_date is epoch milliseconds and passes through unchanged, not
	// just as a JSON number: a handler that divided by 1000 (or otherwise
	// reformatted it) would still satisfy a type-only check.
	if got := int64(num(t, one, "service_date")); got != seedAlarmServiceDate {
		t.Errorf("service_date = %v, want the integer %d unchanged", one["service_date"], seedAlarmServiceDate)
	}
}

// TestAdminAlarms_RegionScoped.
func TestAdminAlarms_RegionScoped(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	id := f.seedAlarm(t, regionPuget, "t", "u")
	if rec := f.do(http.MethodGet, fmt.Sprintf("/api/admin/v1/regions/0/alarms/%d", id), ""); rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if list := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/0/alarms", ""), http.StatusOK); len(list) != 0 {
		t.Errorf("region 0 shows %d of region 1's alarms", len(list))
	}
}
