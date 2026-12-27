package alarms_test

import (
	"context"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestDelayedAlarmRechecksBeforeScheduledFireWindow(t *testing.T) {
	t.Parallel()
	const leadSeconds = 5 * 60
	const scheduledMinutes = 18
	repo := newFakeAlarmRepo(testAlarm(1, leadSeconds))
	sender := &fakeSender{}
	now := base
	scheduled := base.Add(scheduledMinutes * time.Minute)
	oba := fakeOBA{fn: func(context.Context, regions.Region, obaapi.DepartureQuery) (obaapi.Departure, error) {
		predicted := scheduled
		if now.Equal(base) {
			predicted = base.Add(time.Hour)
		}
		return obaapi.Departure{
			ScheduledDepartureTime: scheduled.UnixMilli(),
			PredictedDepartureTime: predicted.UnixMilli(),
			Predicted:              true,
		}, nil
	}}
	scheduler := newScheduler(repo, oba, sender)
	scheduler.Now = func() time.Time { return now }
	scheduler.CheckAll(t.Context())

	scheduledFire := scheduled.Add(-leadSeconds * time.Second)
	got, ok := repo.get(1)
	if !ok || !got.CheckAfter.Before(scheduledFire) {
		t.Errorf("alarm check time = %v, exists=%t, want a recheck before %v", got.CheckAfter, ok, scheduledFire)
	}
	if sender.count() != 0 {
		t.Fatal("alarm fired even though the first prediction was outside the window")
	}

	now = scheduledFire
	scheduler.CheckAll(t.Context())
	if sender.count() != 1 {
		t.Errorf("pushes = %d, want one when the prediction returns to schedule", sender.count())
	}
	if _, ok := repo.get(1); ok {
		t.Error("alarm was not removed after the recovered prediction fired")
	}
}
