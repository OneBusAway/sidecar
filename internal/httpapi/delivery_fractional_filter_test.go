package httpapi

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
)

func TestDeliveryViewsRespectSubsecondStart(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	at := testNow.Truncate(time.Second)
	f.seedDeliveries(t, at, delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusFailed, "earlier", "old"))
	f.seedDeliveries(t, at.Add(time.Second), delivery(regionPuget, deliveries.KindAlarm, deliveries.PlatformIOS, deliveries.StatusSubmitted, "", "new"))
	q := "?since=" + url.QueryEscape(at.Add(500*time.Millisecond).Format(time.RFC3339Nano)) + "&until=" + url.QueryEscape(at.Add(time.Second).Format(time.RFC3339))
	path := "/api/admin/v1/regions/1/push_deliveries"
	rec := f.do(http.MethodGet, path+q, "")
	items := array(t, rec, http.StatusOK)
	if len(items) != 1 || items[0]["token_suffix"] != "new" || totalCount(t, rec.Header()) != 1 {
		t.Errorf("wrong log window: %v", items)
	}
	body := object(t, f.do(http.MethodGet, path+"/summary"+q, ""), http.StatusOK)
	overview, ok := body["overview"].(map[string]any)
	if !ok || overview["attempts"] != float64(1) || overview["failed"] != float64(0) || len(objectsOf(t, body["top_failure_reasons"])) != 0 {
		t.Errorf("wrong summary window: %v", body)
	}
}
