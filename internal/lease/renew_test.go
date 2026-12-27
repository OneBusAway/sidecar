package lease

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// scriptRepo is a Repository replaying scripted Acquire results in order;
// the last result repeats once the script is exhausted.
type scriptRepo struct {
	results []acquireResult
	i       int
}

type acquireResult struct {
	ok  bool
	err error
}

func (r *scriptRepo) Acquire(_ context.Context, _, _ string, _ time.Time, _ time.Duration) (bool, error) {
	res := r.results[min(r.i, len(r.results)-1)]
	r.i++
	return res.ok, res.err
}

func (r *scriptRepo) Release(context.Context, string, string) error { return nil }

// renewHarness drives (*loopState).renew in isolation with a scripted
// Repository and a synthetic clock; no Run loop, no real ticker fires.
type renewHarness struct {
	st     *loopState
	logs   *bytes.Buffer
	ticks  *atomic.Int64
	ticked chan struct{}
	now    time.Time
	base   time.Time
}

func newRenewHarness(t *testing.T, results []acquireResult) *renewHarness {
	t.Helper()
	base := time.Unix(1_700_000_000, 0)
	h := &renewHarness{
		logs:   &bytes.Buffer{},
		ticks:  &atomic.Int64{},
		ticked: make(chan struct{}, 16),
		now:    base,
		base:   base,
	}
	ticker := time.NewTicker(time.Hour)
	t.Cleanup(ticker.Stop)
	h.st = &loopState{
		r: &Runner{
			Repo:   &scriptRepo{results: results},
			Holder: "me",
			Now:    func() time.Time { return h.now },
			Logger: slog.New(slog.NewTextHandler(h.logs, nil)),
		},
		l:        Loop{Name: "alarms", Tick: func(context.Context) { h.ticks.Add(1); h.ticked <- struct{}{} }},
		interval: time.Minute,
		ttl:      time.Minute,
		ticker:   ticker,
	}
	return h
}

// renew runs one renewal at the synthetic instant at.
func (h *renewHarness) renew(at time.Time) {
	h.now = at
	h.st.renew(context.Background())
}

// waitTick waits for one tick, failing instead of hanging if none comes.
func (h *renewHarness) waitTick(t *testing.T) {
	t.Helper()
	select {
	case <-h.ticked:
	case <-time.After(time.Second):
		t.Fatalf("no tick; logs:\n%s", h.logs.String())
	}
}

// acquiredCount is how many times "lease: acquired" has been logged.
func (h *renewHarness) acquiredCount() int { return strings.Count(h.logs.String(), "lease: acquired") }

// acquireFirstTick renews once at the base instant, waits for the
// acquisition tick, and drains it.
func (h *renewHarness) acquireFirstTick(t *testing.T) {
	t.Helper()
	h.renew(h.base)
	select {
	case <-h.ticked:
	case <-time.After(time.Second):
		t.Fatal("no tick on acquisition")
	}
	if h.st.running != nil {
		<-h.st.running
	}
	h.st.tickDone(context.Background())
}

// TestRenewTransientAcquireErrorDoesNotReacquire pins that a transient
// Acquire error inside the TTL does not reset holding: recovery must not
// re-log "lease: acquired", start a fresh tick, or reset the interval
// ticker, because the lease was held throughout. A failed Acquire proves
// nothing -- the row is still ours until its TTL runs out (see stopTick) --
// so it pauses new ticks without counting as a fresh acquisition on the
// next success.
func TestRenewTransientAcquireErrorDoesNotReacquire(t *testing.T) {
	t.Parallel()
	h := newRenewHarness(t, []acquireResult{
		{ok: true}, // renew 1: acquire
		{ok: false, err: errors.New("store blip")}, // renew 2: transient error, inside TTL
		{ok: true}, // renew 3: recovered renewal
	})

	// renew 1: fresh acquisition ticks once and starts the interval.
	h.acquireFirstTick(t)
	if got := h.acquiredCount(); got != 1 {
		t.Fatalf("lease: acquired logged %d times after acquisition, want 1", got)
	}
	// A short interval left in place stands in for "not reset": a reset to
	// st.interval (one minute) would stop it firing within the test.
	h.st.ticker.Reset(20 * time.Millisecond)

	// renew 2: transient Acquire error within the TTL. Nothing ticks; the
	// in-flight window is not cancelled; holding is paused, not reset.
	h.renew(h.base.Add(time.Second))

	// renew 3: store answers again; we still hold the lease. This is a
	// renewal, not a re-acquisition.
	h.renew(h.base.Add(2 * time.Second))

	select {
	case <-h.ticked:
		t.Fatal("recovery from a transient Acquire error started an extra tick")
	case <-time.After(50 * time.Millisecond):
	}
	if got := h.acquiredCount(); got != 1 {
		t.Fatalf("lease: acquired logged %d times, want 1 (transient error must not trigger re-acquisition); logs:\n%s", got, h.logs.String())
	}
	if n := h.ticks.Load(); n != 1 {
		t.Fatalf("ticked %d times, want 1 (recovery must not re-tick); logs:\n%s", n, h.logs.String())
	}
	if !h.st.holding {
		t.Fatal("not holding after a recovered renewal")
	}
	select {
	case <-h.st.ticker.C:
	case <-time.After(time.Second):
		t.Fatal("recovery from a transient Acquire error reset the interval ticker")
	}
}

// TestRenewOutageBeyondTTLReacquires is the inverse boundary of
// TestRenewTransientAcquireErrorDoesNotReacquire: a transient error inside
// the TTL does not count as losing the lease, but once a full TTL has
// passed since the last successful renewal the lease has lapsed, so a later
// success is a fresh acquisition again (acquired logged, an immediate tick,
// the interval ticker reset).
func TestRenewOutageBeyondTTLReacquires(t *testing.T) {
	t.Parallel()
	h := newRenewHarness(t, []acquireResult{
		{ok: true}, // renew 1: acquire
		{ok: false, err: errors.New("store down")}, // renew 2: error; TTL lapses
		{ok: true}, // renew 3: recovered, lease re-acquired
	})

	h.acquireFirstTick(t)

	// Error renewal two minutes later: past the one-minute TTL since the
	// last successful renewal, so the in-flight window is closed and the
	// lease no longer counts as held.
	h.renew(h.base.Add(2 * time.Minute))

	h.renew(h.base.Add(3 * time.Minute))

	h.waitTick(t) // fresh-acquisition tick
	if got := h.acquiredCount(); got != 2 {
		t.Fatalf("lease: acquired logged %d times, want 2 (re-acquisition after the TTL lapsed); logs:\n%s", got, h.logs.String())
	}
	if n := h.ticks.Load(); n != 2 {
		t.Fatalf("ticked %d times, want 2 (fresh acquisition ticks at once)", n)
	}
}

// TestRenewSuccessAfterLapsedTTLReacquires pins that a success arriving
// after the TTL ran out counts as a fresh acquisition even when the error
// renewals before it all landed inside the TTL.
func TestRenewSuccessAfterLapsedTTLReacquires(t *testing.T) {
	t.Parallel()
	h := newRenewHarness(t, []acquireResult{
		{ok: true},
		{ok: false, err: errors.New("store blip")},
		{ok: true},
	})

	h.acquireFirstTick(t)
	h.renew(h.base.Add(30 * time.Second))
	h.renew(h.base.Add(70 * time.Second))

	h.waitTick(t)
	if got := h.acquiredCount(); got != 2 {
		t.Fatalf("lease: acquired logged %d times, want 2 (the TTL lapsed before the success); logs:\n%s", got, h.logs.String())
	}
}

// TestRenewLossAfterBlipIsLogged pins that losing the lease to a peer is
// logged even when the renewal before it failed.
func TestRenewLossAfterBlipIsLogged(t *testing.T) {
	t.Parallel()
	h := newRenewHarness(t, []acquireResult{
		{ok: true},
		{ok: false, err: errors.New("store blip")},
		{ok: false},
	})

	h.acquireFirstTick(t)
	h.renew(h.base.Add(10 * time.Second))
	h.renew(h.base.Add(20 * time.Second))

	if !strings.Contains(h.logs.String(), "lease: lost to another process") {
		t.Fatalf("loss after a blip was not logged; logs:\n%s", h.logs.String())
	}
}

// TestRenewRunsIntervalFireSkippedDuringBlip pins that an interval fire
// skipped while a transient error paused the loop runs on recovery, without
// counting as a fresh acquisition.
func TestRenewRunsIntervalFireSkippedDuringBlip(t *testing.T) {
	t.Parallel()
	h := newRenewHarness(t, []acquireResult{
		{ok: true},
		{ok: false, err: errors.New("store blip")},
		{ok: true},
		{ok: true},
	})

	h.acquireFirstTick(t)
	h.renew(h.base.Add(10 * time.Second))
	h.st.intervalFire(context.Background())
	h.renew(h.base.Add(20 * time.Second))

	h.waitTick(t)
	if got := h.acquiredCount(); got != 1 {
		t.Fatalf("lease: acquired logged %d times, want 1; logs:\n%s", got, h.logs.String())
	}
	<-h.st.running
	h.st.tickDone(context.Background())
	h.renew(h.base.Add(30 * time.Second))
	select {
	case <-h.ticked:
		t.Fatal("the skipped fire ran twice")
	case <-time.After(50 * time.Millisecond):
	}
}
