package lease_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/lease"
)

func TestRunCatchesUpAfterReacquiringWhileCanceledTickFinishes(t *testing.T) {
	t.Parallel()
	repo := newFakeRepo()
	var ticks atomic.Int64
	var canceled atomic.Bool
	cleanup := make(chan struct{})
	finishCleanup := sync.OnceFunc(func() { close(cleanup) })

	const worker = "daily-cleanup"
	stop := start(t, newRunner(repo), lease.Loop{
		Name: worker, Interval: 24 * time.Hour,
		Tick: func(ctx context.Context) {
			if ticks.Add(1) == 1 {
				<-ctx.Done()
				canceled.Store(true)
				<-cleanup
			}
		},
	})
	defer stop()
	defer finishCleanup()
	waitFor(t, "the first tick", func() bool { return ticks.Load() == 1 })

	repo.seed(worker, "peer", time.Now().Add(time.Hour))
	waitFor(t, "the first tick to be canceled", canceled.Load)
	repo.seed(worker, "peer", time.Now().Add(-time.Second))
	waitFor(t, "the lease to be reacquired", func() bool { return repo.holderOf(worker) == "me" })
	if got := ticks.Load(); got != 1 {
		t.Fatalf("started %d ticks before the canceled tick finished", got)
	}

	finishCleanup()
	waitFor(t, "the reacquisition tick after cleanup", func() bool { return ticks.Load() == 2 })
}
