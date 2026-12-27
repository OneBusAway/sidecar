package httpapi

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/pushreg"
)

func TestAdminTestDeviceFiltersApplyBeforeOffset(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	const path = "/api/admin/v1/regions/1/push_registrations?test_device=true"
	seed := func(regionID int64, label, platform string, sandbox, testDevice bool, seen time.Time) {
		t.Helper()
		if err := f.store.PushRegs().Upsert(t.Context(), pushreg.Upsert{
			RegionID: regionID, Token: "fixture-token-" + label, Description: &label,
			OperatingSystem: platform, APNSSandbox: sandbox, TestDevice: &testDevice,
		}, seen); err != nil {
			t.Fatal(err)
		}
	}
	seed(regionPuget, "older sandbox", pushreg.OSIOS, true, true, testNow.Add(-3*time.Minute))
	seed(regionPuget, "newer sandbox", pushreg.OSIOS, true, true, testNow.Add(-2*time.Minute))
	seed(regionPuget, "default route", pushreg.OSIOS, false, true, testNow.Add(-time.Minute))
	seed(regionPuget, "android tester", pushreg.OSAndroid, false, true, testNow)
	seed(regionTampa, "foreign tester", pushreg.OSIOS, true, true, testNow)
	seed(regionPuget, "ordinary device", pushreg.OSIOS, true, false, testNow)

	for _, tc := range []struct {
		query string
		want  []string
		total int64
	}{
		{"&platform=ios&apns_sandbox=true&limit=1&offset=1", []string{"older sandbox"}, 2},
		{"&apns_sandbox=false", []string{"default route"}, 1},
		{"&platform=android", []string{"android tester"}, 1},
	} {
		rec := f.do(http.MethodGet, path+tc.query, "")
		var names []string
		for _, device := range array(t, rec, http.StatusOK) {
			names = append(names, str(t, device, "description"))
		}
		if !slices.Equal(names, tc.want) {
			t.Errorf("%s: names = %v, want %v", tc.query, names, tc.want)
		}
		if total := totalCount(t, rec.Header()); total != tc.total {
			t.Errorf("%s: total = %d, want %d", tc.query, total, tc.total)
		}
	}
	for _, query := range []string{"&platform=unknown", "&apns_sandbox=maybe"} {
		if code := f.do(http.MethodGet, path+query, "").Code; code != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", query, code)
		}
	}
}
