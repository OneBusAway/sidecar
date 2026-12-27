package lease_test

import (
	"context"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/lease"
)

func TestWorkerRunsObservesStandbyAndCompletedTick(t *testing.T) {
	t.Parallel()
	repo := newFakeRepo()
	repo.seed("backup-check", "peer", time.Now().Add(time.Hour))
	runner := newRunner(repo)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		runner.Wait()
	})
	release := make(chan struct{})
	runner.Go(ctx, lease.Loop{Name: "alarms", Interval: time.Hour, Tick: func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}})
	runner.Go(ctx, lease.Loop{Name: "backup-check", Interval: time.Hour, Tick: func(context.Context) {}})
	waitFor(t, "registered workers", func() bool {
		workers := runner.WorkerRuns()
		return len(workers) == 2 && workers[0].Running
	})
	running := runner.WorkerRuns()
	if running[0].Name != "alarms" || running[0].LastStarted.IsZero() || !running[0].LastFinished.IsZero() {
		t.Errorf("running alarm worker = %+v", running[0])
	}
	if standby := running[1]; standby.Name != "backup-check" || standby.Running ||
		!standby.LastStarted.IsZero() || !standby.LastFinished.IsZero() {
		t.Errorf("standby backup worker = %+v", standby)
	}
	close(release)
	waitFor(t, "finished worker", func() bool {
		worker := runner.WorkerRuns()[0]
		return !worker.Running && !worker.LastFinished.IsZero()
	})
	finished := runner.WorkerRuns()[0]
	if !finished.LastStarted.Equal(running[0].LastStarted) || finished.LastFinished.Before(finished.LastStarted) {
		t.Errorf("completed alarm worker = %+v", finished)
	}
}
