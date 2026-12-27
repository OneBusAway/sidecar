package httpapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/lease"
)

func TestAdminWorkerRunsShowsIdleAndRunningLoops(t *testing.T) {
	t.Parallel()
	const path = "/api/admin/v1/worker_runs"
	f := newAdminFixtureWithDeps(t, func(deps *Deps) {
		deps.WorkerRuns = func() []lease.WorkerRun {
			return []lease.WorkerRun{
				{Name: "alarms", Running: true, LastStarted: testNow, LastFinished: testNow.Add(-time.Minute)},
				{Name: "backup-check"},
			}
		}
	})
	rec := f.do(http.MethodGet, path, "")
	rows := array(t, rec, http.StatusOK)
	if len(rows) != 2 || rows[0]["name"] != "alarms" || rows[0]["running"] != true ||
		rows[0]["last_started_at"] != formatInstant(testNow) ||
		rows[0]["last_finished_at"] != formatInstant(testNow.Add(-time.Minute)) {
		t.Fatalf("worker runs = %v, want the running alarm tick and its last completion", rows)
	}
	if rows[1]["name"] != "backup-check" || rows[1]["running"] != false ||
		rows[1]["last_started_at"] != nil || rows[1]["last_finished_at"] != nil {
		t.Errorf("idle worker run = %v, want unobserved backup-check loop", rows[1])
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("worker-run Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	token := f.mintRegionKey(t, regionPuget)
	if got := sendBearer(f.handler, http.MethodGet, path, "", "Bearer "+token); got.Code != http.StatusForbidden {
		t.Errorf("regional worker runs response = %d, want 403", got.Code)
	}
}
