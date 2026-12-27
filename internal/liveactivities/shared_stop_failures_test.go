package liveactivities_test

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/obaapi"
)

func TestLiveActivitiesShareAStopFailureForTheCurrentSweep(t *testing.T) {
	t.Parallel()
	var rows []liveactivities.LiveActivity
	for id := int64(1); id <= 16; id++ {
		row := activity(id, "1_570")
		row.PushToken = "push-" + strconv.FormatInt(id, 10)
		rows = append(rows, row)
	}
	sender := &fakeSender{}
	h := newHarness(t, sender, rows...)
	h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
		return nil, errors.New("upstream returned status 503")
	}

	h.cycle()
	if calls := h.oba.count(); calls != 1 {
		t.Fatalf("failed stop lookups in one sweep = %d, want 1", calls)
	}
	for _, input := range rows {
		row, ok := h.repo.get(input.ID)
		if !ok || row.ConsecutiveFailures != 1 {
			t.Errorf("activity %d did not record one failed lookup: %+v", input.ID, row)
		}
	}

	h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
		return []obaapi.StopArrival{upcoming(8 * time.Minute)}, nil
	}
	h.cycle()
	if calls := h.oba.count(); calls != 2 {
		t.Errorf("stop lookups after recovery = %d, want 2", calls)
	}
	if pushes := len(sender.pushes()); pushes != len(rows) {
		t.Errorf("pushes after recovery = %d, want %d", pushes, len(rows))
	}
	for _, input := range rows {
		row, ok := h.repo.get(input.ID)
		if !ok || row.ConsecutiveFailures != 0 {
			t.Errorf("activity %d did not clear its failure streak: %+v", input.ID, row)
		}
	}
}
