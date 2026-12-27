package alarms_test

import (
	"context"
	"testing"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

func TestAlarmCanceledDuringDepartureLookupDoesNotPush(t *testing.T) {
	t.Parallel()
	store := sqlitetest.Open(t)
	if err := store.Regions().UpsertFromDirectory(t.Context(), []regions.Region{testRegion}, base); err != nil {
		t.Fatal(err)
	}
	repo := store.Alarms()
	alarm, err := repo.Create(t.Context(), alarms.NewAlarm{
		RegionID: testRegionID, Token: "alarm-to-cancel", APIVersion: 2,
		UserPushID: "device-push-token", OperatingSystem: "ios",
		StopID: "stop", TripID: "trip", SecondsBefore: 600, Message: "Departure soon",
	}, 0, base)
	if err != nil {
		t.Fatal(err)
	}
	var deleteErr error
	var lookedUp bool
	oba := fakeOBA{fn: func(ctx context.Context, _ regions.Region, _ obaapi.DepartureQuery) (obaapi.Departure, error) {
		lookedUp = true
		deleteErr = repo.Delete(ctx, alarm.RegionID, alarm.Token)
		return obaapi.Departure{ScheduledDepartureTime: msAt(300)}, nil
	}}
	sender := &fakeSender{}
	newScheduler(repo, oba, sender).CheckAll(t.Context())
	if !lookedUp || deleteErr != nil {
		t.Fatalf("fixture did not cancel the alarm before the lookup returned: looked up=%t, err=%v", lookedUp, deleteErr)
	}
	if sender.count() != 0 {
		t.Errorf("pushes = %d, want none for the canceled alarm", sender.count())
	}
}
