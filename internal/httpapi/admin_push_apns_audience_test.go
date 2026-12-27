package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/OneBusAway/sidecar/internal/pushreg"
)

func TestAlertPushAudiencePreviewBreaksDownAPNSRoutes(t *testing.T) {
	t.Parallel()
	f := newAdminFixture(t)
	id := f.seedPublishedAlert(t, regionPuget, false)
	for index, row := range []struct {
		region          int64
		platform        string
		sandbox, tester bool
	}{
		{regionPuget, "ios", true, true},
		{regionPuget, "ios", true, false},
		{regionPuget, "ios", false, false},
		{regionPuget, "android", false, true},
		{regionTampa, "ios", true, true},
	} {
		if err := f.store.PushRegs().Upsert(t.Context(), pushreg.Upsert{
			RegionID: row.region, Token: fmt.Sprintf("fixture-push-%d", index),
			OperatingSystem: row.platform, APNSSandbox: row.sandbox, TestDevice: &row.tester,
		}, testNow); err != nil {
			t.Fatal(err)
		}
	}
	path := fmt.Sprintf("/api/admin/v1/regions/%d/alerts/%d/push_audience", regionPuget, id)
	plain := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	if _, ok := plain["by_apns_route"]; ok {
		t.Error("an ordinary preview includes the optional APNs breakdown")
	}
	report := object(t, f.do(http.MethodGet, path+"?include=apns&include=languages", ""), http.StatusOK)
	want := map[string]any{
		"sandbox":         map[string]any{"all": float64(2), "test": float64(1)},
		"gateway_default": map[string]any{"all": float64(1), "test": float64(0)},
	}
	if got := report["by_apns_route"]; !reflect.DeepEqual(got, want) {
		t.Errorf("APNs reach = %v, want %v", got, want)
	}
	wantLanguage := map[string]any{"en": map[string]any{"all": float64(4), "test": float64(2)}}
	if got := report["by_language"]; !reflect.DeepEqual(got, wantLanguage) {
		t.Errorf("language reach = %v, want %v", got, wantLanguage)
	}
	if f.waker.calls != 0 {
		t.Errorf("preview woke the sender %d times", f.waker.calls)
	}
}
