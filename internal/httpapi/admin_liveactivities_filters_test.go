package httpapi

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
)

func TestAdminLiveActivities_FiltersBeforePaging(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	sandbox := f.seedLiveActivity(t, regionPuget, "sandbox-failing", testNow.Add(-4*time.Minute), nil)
	production := f.seedLiveActivity(t, regionPuget, "production-failing", testNow.Add(-3*time.Minute), func(in *liveactivities.NewLiveActivity) {
		in.APNSSandbox = false
	})
	atCutoff := f.seedLiveActivity(t, regionPuget, "at-cutoff", testNow.Add(-2*time.Minute), nil)
	f.seedLiveActivity(t, regionPuget, "healthy", testNow.Add(-time.Minute), nil)
	foreign := f.seedLiveActivity(t, regionTampa, "other-region", testNow.Add(-3*time.Minute), nil)
	for _, activity := range []liveactivities.LiveActivity{sandbox, production, foreign} {
		if _, _, err := f.store.LiveActivities().RecordFailure(t.Context(), activity.ID, activity.Revision); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.LiveActivities().RecordPush(t.Context(), production.ID, production.Revision,
		liveactivities.EmptyContentState(), atCutoff.CreatedAt); err != nil {
		t.Fatal(err)
	}

	const path = "/api/admin/v1/regions/1/live_activities"
	for _, tc := range []struct {
		query string
		ids   []int64
		total int64
	}{
		{"?state=failing&apns_environment=sandbox&limit=1", []int64{sandbox.ID}, 1},
		{"?state=failing&apns_environment=production", []int64{production.ID}, 1},
		{"?state=stale", []int64{sandbox.ID}, 1},
		{"?state=failing&limit=1&offset=1", []int64{sandbox.ID}, 2},
		{"?state=failing&limit=1&offset=2", []int64{}, 2},
	} {
		t.Run(tc.query, func(t *testing.T) {
			rec := f.do(http.MethodGet, path+tc.query, "")
			body := object(t, rec, http.StatusOK)
			if got := idsIn(t, objectsOf(t, body["items"])); !reflect.DeepEqual(got, tc.ids) {
				t.Errorf("filtered page = %v, want %v", got, tc.ids)
			}
			if total := totalCount(t, rec.Header()); total != tc.total {
				t.Errorf("X-Total-Count = %d, want %d", total, tc.total)
			}
			summary, _ := body["summary"].(map[string]any)
			if summary["active"] != float64(4) || summary["stale"] != float64(1) || summary["failing"] != float64(2) {
				t.Errorf("whole-region summary = %v, want 4 active, 1 stale and 2 failing", summary)
			}
		})
	}
}

func TestAdminLiveActivities_RejectsUnknownFilters(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	const path = "/api/admin/v1/regions/1/live_activities"
	for _, filter := range []string{"?state=queued", "?apns_environment=staging"} {
		f.assertStatus(t, http.MethodGet, path+filter, "", http.StatusBadRequest, "unknown live activity filter")
	}
}
