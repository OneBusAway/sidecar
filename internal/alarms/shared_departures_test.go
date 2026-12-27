package alarms_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestAlarmSweepSharesIdenticalDepartureLookups(t *testing.T) {
	t.Parallel()
	var rows []alarms.Alarm
	for id := int64(1); id <= 16; id++ {
		rows = append(rows, testAlarm(id, 60))
	}
	for id := int64(17); id <= 20; id++ {
		alarm := testAlarm(id, 60)
		sequence := int64(0)
		alarm.StopSequence = &sequence
		rows = append(rows, alarm)
	}
	withVehicle := testAlarm(21, 60)
	withVehicle.VehicleID = "1_43"
	rows = append(rows, withVehicle)

	var upstreamCalls atomic.Int64
	upstream := fakeOBA{fn: func(context.Context, regions.Region, obaapi.DepartureQuery) (obaapi.Departure, error) {
		upstreamCalls.Add(1)
		return obaapi.Departure{ScheduledDepartureTime: msAt(120)}, nil
	}}
	repo := newFakeAlarmRepo(rows...)
	scheduler := newScheduler(repo, upstream, &fakeSender{})

	for sweep := int64(1); sweep <= 2; sweep++ {
		scheduler.CheckAll(context.Background())
		if got := upstreamCalls.Load(); got != sweep*3 {
			t.Fatalf("after %d sweeps upstream calls = %d, want %d distinct requests", sweep, got, sweep*3)
		}
	}
	for _, row := range rows {
		if _, ok := repo.get(row.ID); !ok {
			t.Errorf("waiting alarm %d was removed", row.ID)
		}
	}
}

func TestSharedDepartureKeepsEachAlarmsFiringWindow(t *testing.T) {
	t.Parallel()
	ready, waiting := testAlarm(1, 300), testAlarm(2, 60)
	var upstreamCalls atomic.Int64
	upstream := fakeOBA{fn: func(context.Context, regions.Region, obaapi.DepartureQuery) (obaapi.Departure, error) {
		upstreamCalls.Add(1)
		return obaapi.Departure{ScheduledDepartureTime: msAt(120)}, nil
	}}
	repo := newFakeAlarmRepo(ready, waiting)
	sender := &fakeSender{}

	newScheduler(repo, upstream, sender).CheckAll(context.Background())

	if got := upstreamCalls.Load(); got != 1 {
		t.Errorf("upstream calls = %d, want 1", got)
	}
	if got := sender.count(); got != 1 {
		t.Errorf("alarms fired = %d, want 1", got)
	}
	if _, ok := repo.get(ready.ID); ok {
		t.Error("ready alarm is still present after firing")
	}
	if _, ok := repo.get(waiting.ID); !ok {
		t.Error("waiting alarm was removed")
	}
}
