package alarms_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestAlarmRequiresBoardableDeparture(t *testing.T) {
	for _, tc := range []struct {
		name       string
		boardable  any
		wantPushes int
	}{
		{"boarding disabled", false, 0},
		{"boarding enabled", true, 1},
		{"legacy response", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alarm := testAlarm(1, 600)
			entry := map[string]any{"tripId": alarm.TripID, "scheduledDepartureTime": msAt(300)}
			if tc.boardable != nil {
				entry["departureEnabled"] = tc.boardable
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				err := json.NewEncoder(w).Encode(map[string]any{
					"code": 200, "data": map[string]any{"entry": entry},
				})
				if err != nil {
					t.Errorf("write departure: %v", err)
				}
			}))
			defer upstream.Close()

			repo := newFakeAlarmRepo(alarm)
			sender := &fakeSender{}
			scheduler := newScheduler(repo, obaapi.New("test", upstream.Client(), testLogger()), sender)
			region := testRegion
			region.OBABaseURL = upstream.URL
			scheduler.Regions = fakeRegions{regions: map[int64]regions.Region{region.ID: region}}

			for i := 0; i < 3; i++ {
				scheduler.CheckAll(context.Background())
			}
			if got := sender.count(); got != tc.wantPushes {
				t.Errorf("sent %d pushes, want %d", got, tc.wantPushes)
			}
			if _, exists := repo.get(alarm.ID); exists {
				t.Error("alarm remains after three checks")
			}
		})
	}
}
