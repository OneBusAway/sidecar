package httpapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestAdminAlarmsFilterQueueBeforePaging(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	ready := f.seedAlarm(t, regionPuget, "ready", "device-ready")
	later := f.seedAlarm(t, regionPuget, "later", "device-later")
	readyFailed := f.seedAlarm(t, regionPuget, "ready-failed", "device-ready-failed")
	laterFailed := f.seedAlarm(t, regionPuget, "later-failed", "device-later-failed")
	foreign := f.seedAlarm(t, regionTampa, "foreign-failed", "device-foreign")
	for _, id := range []int64{later, laterFailed} {
		if err := f.store.Alarms().Defer(t.Context(), id, testNow.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{readyFailed, laterFailed, foreign} {
		if _, err := f.store.Alarms().RecordFailure(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/api/admin/v1/regions/1/alarms"
	for _, tc := range []struct {
		query     string
		wantID    int64
		wantCount string
		wantNext  string
	}{
		{query: "queue=failing&limit=1", wantID: readyFailed, wantCount: "2", wantNext: fmt.Sprint(readyFailed)},
		{query: fmt.Sprintf("queue=failing&limit=1&cursor=%d", readyFailed), wantID: laterFailed, wantCount: "2"},
		{query: "queue=deferred&limit=1&order=desc", wantID: laterFailed, wantCount: "2"},
		{query: "queue=deferred&limit=1&order=desc&offset=1", wantID: later, wantCount: "2"},
		{query: "queue=due&limit=1", wantID: ready, wantCount: "2", wantNext: fmt.Sprint(ready)},
	} {
		w := f.do(http.MethodGet, path+"?"+tc.query, "")
		rows := array(t, w, http.StatusOK)
		if len(rows) != 1 || int64(num(t, rows[0], "id")) != tc.wantID {
			t.Errorf("%s gave %v, want alarm %d", tc.query, rows, tc.wantID)
		}
		if count := w.Header().Get("X-Total-Count"); count != tc.wantCount {
			t.Errorf("%s total = %q, want %q", tc.query, count, tc.wantCount)
		}
		if cursor := w.Header().Get(nextCursorHeader); cursor != tc.wantNext {
			t.Errorf("%s next cursor = %q, want %q", tc.query, cursor, tc.wantNext)
		}
	}
	w := f.do(http.MethodGet, path+"?queue=unknown", "")
	if w.Code != http.StatusBadRequest {
		t.Errorf("unknown queue status = %d, want 400", w.Code)
	}
}
