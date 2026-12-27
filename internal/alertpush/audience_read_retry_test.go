package alertpush_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/pushreg"
)

type unreadableAlert struct{ alerts.Repository }

func (unreadableAlert) Get(context.Context, int64) (alerts.Alert, error) {
	return alerts.Alert{}, errors.New("alert store unavailable")
}

type unreadableAudience struct{ pushreg.Repository }

func (unreadableAudience) ListAudience(context.Context, int64, bool, int64, int) ([]pushreg.Registration, error) {
	return nil, errors.New("audience page unavailable")
}

type uncountableAudience struct{ pushreg.Repository }

func (uncountableAudience) CountAudience(context.Context, int64, bool) (pushreg.AudienceCount, error) {
	return pushreg.AudienceCount{}, errors.New("audience count unavailable")
}

func TestPersistentAudienceReadFailureExhaustsAttempts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wrap    func(pushreg.Repository) pushreg.Repository
		wantErr string
	}{
		{"list", func(r pushreg.Repository) pushreg.Repository { return unreadableAudience{r} }, "list audience: audience page unavailable"},
		{"count", func(r pushreg.Repository) pushreg.Repository { return uncountableAudience{r} }, "count audience: audience count unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) { testPersistentAudienceReadFailure(t, tc.wrap, tc.wantErr) })
	}
}

func testPersistentAudienceReadFailure(t *testing.T, wrap func(pushreg.Repository) pushreg.Repository, wantErr string) {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "recipient", false)
	p, err := f.enq.Enqueue(ctx, a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	now := base
	sender := &fakeSender{}
	d := newDispatcher(f, sender, &now)
	d.PushRegs = wrap(d.PushRegs)
	for range alertpush.MaxAttempts {
		d.RunOnce(ctx)
		now = now.Add(alertpush.StuckAfter + time.Minute)
	}
	got, err := f.store.AlertPushes().Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != alertpush.StatusFailed || got.Attempts != alertpush.MaxAttempts || got.LastError != wantErr || got.BatchCursor != 0 || len(sender.calls) != 0 {
		t.Fatalf("push never reached a failure state: %+v", got)
	}
}

func TestPersistentAlertReadFailureExhaustsAttempts(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "recipient", false)
	p, err := f.enq.Enqueue(ctx, a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	now := base
	sender := &fakeSender{}
	d := newDispatcher(f, sender, &now)
	d.Alerts = unreadableAlert{d.Alerts}

	const wantErr = "load alert: alert store unavailable"
	for i := 1; i <= alertpush.MaxAttempts; i++ {
		d.RunOnce(ctx)
		got, getErr := f.store.AlertPushes().Get(ctx, p.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if got.Attempts != int64(i) || got.LastError != wantErr {
			t.Fatalf("attempt %d: got attempts=%d last_error=%q, want attempts=%d last_error=%q",
				i, got.Attempts, got.LastError, i, wantErr)
		}
		if i < alertpush.MaxAttempts && got.Status != alertpush.StatusSending {
			t.Fatalf("attempt %d: status = %q, want %q", i, got.Status, alertpush.StatusSending)
		}
		now = now.Add(alertpush.StuckAfter + time.Minute)
	}

	// One extra cycle after exhausting attempts must not retry a failed push.
	d.RunOnce(ctx)
	got, err := f.store.AlertPushes().Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != alertpush.StatusFailed || got.Attempts != alertpush.MaxAttempts || got.LastError != wantErr || got.CompletedAt == nil || got.BatchCursor != 0 || len(sender.calls) != 0 {
		t.Fatalf("push after exhausted alert read failures: %+v (sender calls=%d)", got, len(sender.calls))
	}
}
