package alertpush_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/pushreg"
)

type unreadableAudience struct{ pushreg.Repository }

func (unreadableAudience) ListAudience(context.Context, int64, bool, int64, int) ([]pushreg.Registration, error) {
	return nil, errors.New("audience page unavailable")
}
func TestPersistentAudienceReadFailureExhaustsAttempts(t *testing.T) {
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
	d.PushRegs = unreadableAudience{d.PushRegs}
	for range alertpush.MaxAttempts {
		d.RunOnce(ctx)
		now = now.Add(alertpush.StuckAfter + time.Minute)
	}
	got, err := f.store.AlertPushes().Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != alertpush.StatusFailed || got.Attempts != alertpush.MaxAttempts || got.BatchCursor != 0 || len(sender.calls) != 0 {
		t.Fatalf("push never reached a failure state: %+v", got)
	}
}
