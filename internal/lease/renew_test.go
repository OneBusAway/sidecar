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

// TestRenewTransientAcquireErrorDoesNotReacquire pins that a transient
// Acquire error inside the TTL does not reset holding: recovery must not
// re-log "lease: acquired", start a fresh tick, or reset the interval
// ticker, because the lease was held throughout. A failed Acquire proves
// nothing -- the row is still ours until its TTL runs out (see stopTick) --
// so it pauses new ticks without counting as a fresh acquisition on the
// next success.
func TestRenewTransientAcquireErrorDoesNotReacquire(t *testing.T) {
	t.Parallel()

	base := time.Unix(1_700_000_000, 0)
	var now time.Time = base
	repo := &scriptRepo{results: []acquireResult{
		{ok: true}, // renew 1: acquire
		{ok: false, err: errors.New("store blip")}, // renew 2: transient error, inside TTL
		{ok: true}, // renew 3: recovered renewal
	}}
	var logs bytes.Buffer
	r := &Runner{
		Repo:   repo,
		Holder: "me",
		Now:    func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	var ticks atomic.Int64
	ticked := make(chan struct{}, 16)
	st := &loopState{
		r:        r,
		l:        Loop{Name: "alarms", Tick: func(context.Context) { ticks.Add(1); ticked <- struct{}{} }},
		interval: time.Minute,
		ttl:      time.Minute,
		ticker:   ticker,
	}
	ctx := context.Background()

	// renew 1: fresh acquisition ticks once and starts the interval.
	now = base
	st.renew(ctx)
	select {
	case <-ticked:
	case <-time.After(time.Second):
		t.Fatal("no tick on acquisition")
	}
	if st.running != nil {
		<-st.running
	}
	st.tickDone()
	if got := strings.Count(logs.String(), "lease: acquired"); got != 1 {
		t.Fatalf("lease: acquired logged %d times after acquisition, want 1", got)
	}

	// renew 2: transient Acquire error within the TTL. Nothing ticks; the
	// in-flight window is not cancelled; holding is paused, not reset.
	now = base.Add(time.Second)
	st.renew(ctx)

	// renew 3: store answers again; we still hold the lease. This is a
	// renewal, not a re-acquisition.
	now = base.Add(2 * time.Second)
	st.renew(ctx)

	select {
	case <-ticked:
		t.Fatal("recovery from a transient Acquire error started an extra tick")
	case <-time.After(50 * time.Millisecond):
	}
	if got := strings.Count(logs.String(), "lease: acquired"); got != 1 {
		t.Fatalf("lease: acquired logged %d times, want 1 (transient error must not trigger re-acquisition); logs:\n%s", got, logs.String())
	}
	if n := ticks.Load(); n != 1 {
		t.Fatalf("ticked %d times, want 1 (recovery must not re-tick); logs:\n%s", n, logs.String())
	}
	if !st.holding {
		t.Fatal("not holding after a recovered renewal")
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

	base := time.Unix(1_700_000_000, 0)
	var now time.Time = base
	repo := &scriptRepo{results: []acquireResult{
		{ok: true}, // renew 1: acquire
		{ok: false, err: errors.New("store down")}, // renew 2: error; TTL lapses
		{ok: true}, // renew 3: recovered, lease re-acquired
	}}
	var logs bytes.Buffer
	r := &Runner{
		Repo:   repo,
		Holder: "me",
		Now:    func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	var ticks atomic.Int64
	ticked := make(chan struct{}, 16)
	st := &loopState{
		r:        r,
		l:        Loop{Name: "alarms", Tick: func(context.Context) { ticks.Add(1); ticked <- struct{}{} }},
		interval: time.Minute,
		ttl:      time.Minute,
		ticker:   ticker,
	}
	ctx := context.Background()

	now = base
	st.renew(ctx)
	<-ticked
	if st.running != nil {
		<-st.running
	}
	st.tickDone()

	// Error renewal two minutes later: past the one-minute TTL since the
	// last successful renewal, so the in-flight window is closed and the
	// lease no longer counts as held.
	now = base.Add(2 * time.Minute)
	st.renew(ctx)

	now = base.Add(3 * time.Minute)
	st.renew(ctx)

	<-ticked // fresh-acquisition tick
	if got := strings.Count(logs.String(), "lease: acquired"); got != 2 {
		t.Fatalf("lease: acquired logged %d times, want 2 (re-acquisition after the TTL lapsed); logs:\n%s", got, logs.String())
	}
	if n := ticks.Load(); n != 2 {
		t.Fatalf("ticked %d times, want 2 (fresh acquisition ticks at once)", n)
	}
}
