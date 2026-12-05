package httpapi_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/httpapi"
	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

// TestFeedbackMaskedTokenWarnsOnce (SC-06): with gorush's default
// log.hide_token the feedback token arrives with '*' in place of its first
// and last ten characters and can never match a stored token, so dead-token
// pruning silently never happens. The webhook says so once, loudly, and
// does not try to delete by the masked value.
func TestFeedbackMaskedTokenWarnsOnce(t *testing.T) {
	t.Parallel()
	store := sqlitetest.Open(t)
	putRegion(t, store.Regions(), 1)
	repo := &fakePushRepo{real: store.PushRegs()}
	var logs bytes.Buffer
	h := httpapi.NewRouter(httpapi.Deps{
		PushRegs: repo,
		Regions:  store.Regions(),
		Now:      func() time.Time { return base },
		Logger:   slog.New(slog.NewTextHandler(&logs, nil)),
	})
	body := `{"type":"failed-push","platform":"ios","token":"**********4bc779f968465506ef**********","error":"Unregistered"}`
	for range 2 {
		if rec := feedbackRequest(t, h, body); rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
	}
	if repo.deleteByTokenCalled {
		t.Error("deleted by a masked token")
	}
	if n := strings.Count(logs.String(), "GORUSH_LOG_HIDE_TOKEN"); n != 1 {
		t.Fatalf("masked-token warnings = %d, want 1; logs:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("warning is not loud: %s", logs.String())
	}
}

// TestFeedbackMaskedAlertPushDoesNotSkewAccounting verifies that async webhook
// bounces carrying masked tokens do not record bogus/colliding hashes in
// alert_push_failures or diverge from push_deliveries, while per-notif_id
// delivery rows (alarms/live activities) still update normally.
func TestFeedbackMaskedAlertPushDoesNotSkewAccounting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := sqlitetest.Open(t)
	putRegion(t, store.Regions(), 1)
	alertID := publishAlert(t, store.Alerts(), 1, "Route 40 detour", false)
	for _, tok := range []string{"tok-a", "tok-b"} {
		if err := store.PushRegs().Upsert(ctx, pushreg.Upsert{RegionID: 1, Token: tok, OperatingSystem: "ios"}, base); err != nil {
			t.Fatal(err)
		}
	}
	enq := &alertpush.Enqueuer{Repo: store.AlertPushes(), Alerts: store.Alerts(), PushRegs: store.PushRegs()}
	p, err := enq.Enqueue(ctx, alertID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.AlertPushes().SetDeviceCount(ctx, p.ID, 2, base); err != nil {
		t.Fatal(err)
	}
	pushID := p.ID
	if recErr := store.Deliveries().Record(ctx, []deliveries.Delivery{
		{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS, Status: deliveries.StatusSubmitted, NotifID: "delivery:alarm:a1"},
		{RegionID: 1, Kind: deliveries.KindAlert, Platform: deliveries.PlatformIOS, Status: deliveries.StatusSubmitted, AlertPushID: &pushID, TokenHash: deliveries.TokenHash("tok-a")},
		{RegionID: 1, Kind: deliveries.KindAlert, Platform: deliveries.PlatformIOS, Status: deliveries.StatusSubmitted, AlertPushID: &pushID, TokenHash: deliveries.TokenHash("tok-b")},
	}, base); recErr != nil {
		t.Fatal(recErr)
	}

	rec := deliveries.NewRecorder(store.Deliveries(), func() time.Time { return base.Add(time.Minute) }, nil)
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	var logs bytes.Buffer
	h := httpapi.NewRouter(httpapi.Deps{
		PushRegs:         store.PushRegs(),
		AlertPushes:      store.AlertPushes(),
		Deliveries:       store.Deliveries(),
		DeliveryRecorder: rec,
		Regions:          store.Regions(),
		Now:              func() time.Time { return base.Add(time.Minute) },
		Logger:           slog.New(slog.NewTextHandler(&logs, nil)),
	})

	feedbackOK(t, h, "masked alert bounce 1", fmt.Sprintf(`{"type":"failed-push","platform":"ios","token":"**********","error":"Unregistered","notif_id":%q}`, alertpush.NotifID(p.ID)))
	feedbackOK(t, h, "masked alert bounce 2", fmt.Sprintf(`{"type":"failed-push","platform":"ios","token":"**********","error":"BadDeviceToken","notif_id":%q}`, alertpush.NotifID(p.ID)))
	feedbackOK(t, h, "masked alarm bounce", `{"type":"failed-push","platform":"ios","token":"**********","error":"Unregistered","notif_id":"delivery:alarm:a1"}`)
	rec.Flush()

	gotPush, err := store.AlertPushes().Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPush.FailedCount != 0 || len(gotPush.FailureReasons) != 0 {
		t.Errorf("masked webhook altered alert push failures: count=%d reasons=%+v, want 0 and empty",
			gotPush.FailedCount, gotPush.FailureReasons)
	}
	alertFailed, _ := store.Deliveries().Count(ctx, deliveries.Filter{RegionID: 1, Kind: deliveries.KindAlert, Status: string(deliveries.StatusFailed)})
	if alertFailed != 0 {
		t.Errorf("alert delivery failed count = %d, want 0", alertFailed)
	}
	alarmFailed, _ := store.Deliveries().Count(ctx, deliveries.Filter{RegionID: 1, Kind: deliveries.KindAlarm, Status: string(deliveries.StatusFailed)})
	if alarmFailed != 1 {
		t.Errorf("alarm delivery failed count = %d, want 1 (notif_id-keyed flip must still run)", alarmFailed)
	}
	if n := strings.Count(logs.String(), "GORUSH_LOG_HIDE_TOKEN"); n != 1 {
		t.Errorf("masked-token warnings = %d, want 1", n)
	}
}
