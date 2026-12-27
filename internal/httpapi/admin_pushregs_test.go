package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/pushreg"
)

// TestAdminPushRegistrations_Count. Counts only: no token listing exists,
// and adding one later must be a deliberate change rather than a field.
func TestAdminPushRegistrations_Count(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	f.seedRegistrationOn(t, regionPuget, "ios-1", "ios", false)
	f.seedRegistrationOn(t, regionPuget, "ios-2", "ios", true)
	f.seedRegistrationOn(t, regionPuget, "android-1", "android", false)
	f.seedRegistrationOn(t, regionTampa, "elsewhere", "ios", false)

	got := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/push_registrations/count", ""), http.StatusOK)
	assertKeys(t, "counts", got, []string{"total", "ios", "android", "test"})
	if got["total"] != float64(3) || got["ios"] != float64(2) || got["android"] != float64(1) {
		t.Errorf("counts = %v", got)
	}
	test, _ := got["test"].(map[string]any)
	if test["total"] != float64(1) || test["ios"] != float64(1) || test["android"] != float64(0) {
		t.Errorf("test counts = %v", got["test"])
	}
	if strings.Contains(bodyText(f.do(http.MethodGet, "/api/admin/v1/regions/1/push_registrations/count", "")), "ios-1") {
		t.Error("a token reached the response")
	}
}

func TestAdminPushRegistrations_Activity(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	testDevice := true
	for _, data := range []struct {
		region          int64
		token, platform string
		age             time.Duration
		test            *bool
	}{
		{regionPuget, "registration-now", "ios", 0, &testDevice},
		{regionPuget, "registration-week-edge", "android", 7 * 24 * time.Hour, nil},
		{regionPuget, "registration-just-older", "ios", 7*24*time.Hour + time.Second, nil},
		{regionPuget, "registration-month-edge", "ios", 30 * 24 * time.Hour, &testDevice},
		{regionPuget, "registration-quarter-edge", "android", 90 * 24 * time.Hour, nil},
		{regionPuget, "registration-old", "ios", 120 * 24 * time.Hour, nil},
		{regionTampa, "registration-foreign", "ios", 0, &testDevice},
	} {
		in := pushreg.Upsert{RegionID: data.region, Token: data.token, OperatingSystem: data.platform, TestDevice: data.test}
		if err := f.store.PushRegs().Upsert(context.Background(), in, testNow.Add(-data.age)); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/api/admin/v1/regions/1/push_registrations/count"
	result := object(t, f.do(http.MethodGet, path+"?include=activity", ""), http.StatusOK)
	activity, ok := result["activity"].(map[string]any)
	if !ok {
		t.Fatalf("activity summary absent: %v", result)
	}
	for _, want := range []struct {
		key       string
		all, test float64
	}{
		{"last_7_days", 2, 1}, {"days_7_to_30", 2, 1}, {"days_30_to_90", 1, 0}, {"older_than_90_days", 1, 0},
	} {
		got, _ := activity[want.key].(map[string]any)
		if got["total"] != want.all || got["test"] != want.test {
			t.Errorf("activity[%s] = %v, want total %v and test %v", want.key, got, want.all, want.test)
		}
	}
	if result["total"] != float64(6) || result["ios"] != float64(4) || result["android"] != float64(2) {
		t.Fatalf("original counts = %v", result)
	}
	empty := object(t, f.do(http.MethodGet, "/api/admin/v1/regions/2/push_registrations/count?include=activity", ""), http.StatusOK)
	emptyActivity, _ := empty["activity"].(map[string]any)
	if len(emptyActivity) != 4 || empty["total"] != float64(0) {
		t.Fatalf("empty region response = %v", empty)
	}
	if result := object(t, f.do(http.MethodGet, path, ""), http.StatusOK); result["activity"] != nil {
		t.Fatalf("unexpected activity for default request: %v", result)
	}
}
