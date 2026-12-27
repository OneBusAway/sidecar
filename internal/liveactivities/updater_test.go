package liveactivities_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/deliveries/deliveriestest"
	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/push"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// --- fakes ---------------------------------------------------------------

type fakeRepo struct {
	mu   sync.Mutex
	rows map[int64]liveactivities.LiveActivity
	// reregisterAfterList bumps every listed row's stored revision as List
	// returns, modelling a re-registration racing the sweep.
	reregisterAfterList bool
}

func newFakeRepo(rows ...liveactivities.LiveActivity) *fakeRepo {
	r := &fakeRepo{rows: map[int64]liveactivities.LiveActivity{}}
	for _, la := range rows {
		r.rows[la.ID] = la
	}
	return r
}

func (r *fakeRepo) Upsert(context.Context, liveactivities.NewLiveActivity, time.Time) (liveactivities.LiveActivity, error) {
	return liveactivities.LiveActivity{}, errors.New("not implemented")
}
func (r *fakeRepo) Delete(context.Context, int64, string) error { return liveactivities.ErrNotFound }
func (r *fakeRepo) DeleteByID(_ context.Context, id, revision int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	la, ok := r.rows[id]
	if !ok || la.Revision != revision {
		return false, nil
	}
	delete(r.rows, id)
	return true, nil
}
func (r *fakeRepo) DeleteByPushToken(context.Context, string) (int64, error) { return 0, nil }
func (r *fakeRepo) List(context.Context) ([]liveactivities.LiveActivity, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]liveactivities.LiveActivity, 0, len(r.rows))
	for id, la := range r.rows {
		out = append(out, la)
		if r.reregisterAfterList {
			// Simulate a token-rotation re-POST landing right after the
			// sweep read this row: the stored revision moves on.
			la.Revision++
			r.rows[id] = la
		}
	}
	return out, nil
}
func (r *fakeRepo) RevisionMatches(_ context.Context, id, revision int64) (bool, error) {
	row, found := r.get(id)
	return found && row.Revision == revision, nil
}
func (r *fakeRepo) RecordFailure(_ context.Context, id, revision int64) (int64, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	la, ok := r.rows[id]
	if !ok {
		return 0, false, liveactivities.ErrNotFound
	}
	if la.Revision != revision {
		return 0, false, nil
	}
	la.ConsecutiveFailures++
	r.rows[id] = la
	return la.ConsecutiveFailures, true, nil
}
func (r *fakeRepo) ResetFailures(_ context.Context, id, revision int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	la, ok := r.rows[id]
	if !ok || la.Revision != revision {
		return nil
	}
	la.ConsecutiveFailures = 0
	r.rows[id] = la
	return nil
}
func (r *fakeRepo) RecordPush(_ context.Context, id, revision int64, state liveactivities.ContentState, at time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	la, ok := r.rows[id]
	if !ok || la.Revision != revision {
		return false, nil
	}
	la.LastContentState = state
	la.LastPushedAt = &at
	r.rows[id] = la
	return true, nil
}
func (r *fakeRepo) Usage(context.Context, int64, string, string, string, time.Time) (liveactivities.Usage, error) {
	return liveactivities.Usage{}, nil
}
func (r *fakeRepo) SnapshotWithActive(context.Context, int64, time.Time, time.Time, liveactivities.ActivePageRequest) (liveactivities.ActivePage, error) {
	panic("not used by the updater")
}
func (r *fakeRepo) get(id int64) (liveactivities.LiveActivity, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	la, ok := r.rows[id]
	return la, ok
}

type fakeRegions struct {
	regions map[int64]regions.Region
	err     error // non-nil: every Get fails with this
}

func (f fakeRegions) Get(_ context.Context, id int64) (regions.Region, error) {
	if f.err != nil {
		return regions.Region{}, f.err
	}
	r, ok := f.regions[id]
	if !ok {
		return regions.Region{}, regions.ErrNotFound
	}
	return r, nil
}
func (f fakeRegions) List(context.Context) ([]regions.Region, error) { return nil, nil }
func (f fakeRegions) UpsertFromDirectory(context.Context, []regions.Region, time.Time) error {
	return nil
}
func (f fakeRegions) SetLocalFields(context.Context, int64, regions.LocalFields, time.Time) error {
	return nil
}
func (f fakeRegions) PatchLocalFields(context.Context, int64, regions.LocalFieldPatch, time.Time) (regions.Region, error) {
	return regions.Region{}, nil
}

type fakeOBA struct {
	mu    sync.Mutex
	calls int
	fn    func(q obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error)
}

func (f *fakeOBA) ArrivalsAndDeparturesForStop(_ context.Context, _ regions.Region, q obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.fn(q)
}
func (f *fakeOBA) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

type fakeSender struct {
	mu   sync.Mutex
	sent []push.LiveActivityPush
	err  error
}

func (s *fakeSender) SendLiveActivity(_ context.Context, p push.LiveActivityPush) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, p)
	return nil
}
func (s *fakeSender) pushes() []push.LiveActivityPush {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]push.LiveActivityPush(nil), s.sent...)
}

// clock is an advancing fake: a fixed Now would never expire the stop cache
// or advance the push timestamp (design spec §8).
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

var base = time.Date(2026, 1, 9, 18, 0, 0, 0, time.UTC)

func upcoming(offset time.Duration) obaapi.StopArrival {
	// entry() (contentstate_test.go) measures offsets from that file's `now`;
	// folding the difference into the offset rebases the entry onto base.
	return entry(base.Sub(now)+offset, 0)
}

func activity(id int64, stop string) liveactivities.LiveActivity {
	return liveactivities.LiveActivity{
		ID: id, RegionID: 1, Token: "tok", ActivityID: "act", PushToken: "push-" + stop, APNSSandbox: true,
		StopID: stop, RouteShortName: "44", TripHeadsign: "Ballard",
		LastContentState: liveactivities.EmptyContentState(), ExpiresAt: base.Add(8 * time.Hour),
	}
}

type harness struct {
	repo   *fakeRepo
	oba    *fakeOBA
	sender *fakeSender
	clk    *clock
	u      *liveactivities.Updater
}

func newHarness(t *testing.T, sender *fakeSender, rows ...liveactivities.LiveActivity) *harness {
	t.Helper()
	h := &harness{
		repo: newFakeRepo(rows...),
		oba: &fakeOBA{fn: func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			return []obaapi.StopArrival{upcoming(5 * time.Minute)}, nil
		}},
		sender: sender,
		clk:    &clock{t: base},
	}
	var s push.LiveActivitySender
	if sender != nil {
		s = sender
	}
	h.u = liveactivities.NewUpdater(h.repo,
		fakeRegions{regions: map[int64]regions.Region{1: {ID: 1, OBABaseURL: "https://example.org/", OBAAPIKey: "k"}}},
		h.oba, s, h.clk.now, slog.New(slog.DiscardHandler))
	return h
}

// cycle runs one CheckAll after advancing the clock one minute, like the
// production ticker.
func (h *harness) cycle() { h.clk.advance(time.Minute); h.u.CheckAll(context.Background()) }

// --- tests ---------------------------------------------------------------

func TestFirstCyclePushesUpdateWithStaleDateAndRecords(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.cycle()
	p := s.pushes()
	if len(p) != 1 {
		t.Fatalf("pushes = %d, want 1", len(p))
	}
	if p[0].Event != "update" || p[0].Token != "push-1_570" || !p[0].Sandbox {
		t.Errorf("push = %+v", p[0])
	}
	if !p[0].StaleDate.Equal(h.clk.now().Add(liveactivities.StaleAfter)) || !p[0].DismissalDate.IsZero() {
		t.Errorf("stale=%v dismissal=%v", p[0].StaleDate, p[0].DismissalDate)
	}
	if !p[0].Timestamp.Equal(h.clk.now()) {
		t.Errorf("timestamp = %v, want %v", p[0].Timestamp, h.clk.now())
	}
	state, ok := p[0].ContentState.(liveactivities.ContentState)
	if !ok || len(state.Arrivals) != 1 {
		t.Errorf("content state = %#v", p[0].ContentState)
	}
	row, _ := h.repo.get(1)
	if row.LastPushedAt == nil || !row.LastPushedAt.Equal(h.clk.now()) || len(row.LastContentState.Arrivals) != 1 {
		t.Errorf("RecordPush not applied: %+v", row)
	}
}

func TestKeepaliveBoundaryAndUnchangedState(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.cycle() // first push at base+60s
	h.clk.advance(54 * time.Second)
	h.u.CheckAll(context.Background())
	if len(s.pushes()) != 1 {
		t.Fatalf("unchanged state at 54s must not push; got %d", len(s.pushes()))
	}
	h.clk.advance(time.Second) // 55s since last push
	h.u.CheckAll(context.Background())
	p := s.pushes()
	if len(p) != 2 {
		t.Fatalf("keepalive at 55s must push; got %d", len(p))
	}
	// Pins pushTimestamp's now-wins branch with a non-nil last: the clock
	// has advanced past LastPushedAt, so the keepalive's timestamp must be
	// exactly now, not last+1s.
	if !p[1].Timestamp.Equal(h.clk.now()) {
		t.Errorf("keepalive timestamp = %v, want now (%v)", p[1].Timestamp, h.clk.now())
	}
}

// TestChangedStateInsideKeepaliveWindowPushes is simplified per the brief's
// Step 4 fallback: the original choreography (advance past the stop cache
// TTL while staying inside the keepalive window) fights the cache in a way
// that's fragile to reason about. Instead: record a push at `now` with the
// EMPTY state (Changed is true against whatever comes back from the still-
// warm cache; the keepalive is not due), then run CheckAll without moving
// the clock and assert a second push happened.
func TestChangedStateInsideKeepaliveWindowPushes(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.cycle()
	_, _ = h.repo.RecordPush(context.Background(), 1, 0, liveactivities.EmptyContentState(), h.clk.now())
	h.u.CheckAll(context.Background())
	if len(s.pushes()) != 2 {
		t.Fatalf("changed state must push even inside the keepalive window; got %d", len(s.pushes()))
	}
}

// TestTimestampAdvancesWhenClockDoesNot is simplified per the brief's Step 4
// fallback for the same reason as above: record a push at `now` with the
// EMPTY state (Changed true, keepalive not due), run CheckAll without
// advancing the clock, and assert the new push's Timestamp is now+1s.
func TestTimestampAdvancesWhenClockDoesNot(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.cycle()
	_, _ = h.repo.RecordPush(context.Background(), 1, 0, liveactivities.EmptyContentState(), h.clk.now())
	h.u.CheckAll(context.Background())
	p := s.pushes()
	if len(p) != 2 {
		t.Fatalf("pushes = %d", len(p))
	}
	if !p[1].Timestamp.After(p[0].Timestamp) || !p[1].Timestamp.Equal(h.clk.now().Add(time.Second)) {
		t.Errorf("timestamp must be last_pushed_at+1s when the clock has not moved: got %v (prev %v, now %v)", p[1].Timestamp, p[0].Timestamp, h.clk.now())
	}
	// The stored watermark must not trail the timestamp APNs actually saw:
	// RecordPush must be called with ts (now+1s here), not the stalled now.
	row, ok := h.repo.get(1)
	if !ok || row.LastPushedAt == nil || !row.LastPushedAt.Equal(p[1].Timestamp) {
		t.Errorf("RecordPush watermark = %v, want %v (the pushed timestamp, not now)", row.LastPushedAt, p[1].Timestamp)
	}
}

func TestExpiredEndsWithEndPushThenDelete(t *testing.T) {
	s := &fakeSender{}
	la := activity(1, "1_570")
	la.ExpiresAt = base.Add(30 * time.Second)
	la.LastContentState = liveactivities.ContentState{Arrivals: []liveactivities.ArrivalInfo{{DepartureTime: 1, ScheduleStatus: "on_time"}}}
	h := newHarness(t, s, la)
	h.cycle()
	p := s.pushes()
	if len(p) != 1 || p[0].Event != "end" {
		t.Fatalf("pushes = %+v, want one end", p)
	}
	if !p[0].DismissalDate.Equal(h.clk.now().Add(liveactivities.DismissAfterEnd)) || !p[0].StaleDate.IsZero() {
		t.Errorf("end push dates: %+v", p[0])
	}
	if st := p[0].ContentState.(liveactivities.ContentState); len(st.Arrivals) != 1 {
		t.Errorf("end push must reuse last state: %+v", st)
	}
	if _, ok := h.repo.get(1); ok {
		t.Error("expired row must be deleted")
	}
	if h.oba.count() != 0 {
		t.Error("expiry must not fetch upstream")
	}
}

func TestThreeEmptyCyclesEndTwoDoNot(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) { return nil, nil }
	h.cycle()
	h.cycle()
	row, ok := h.repo.get(1)
	if !ok || row.ConsecutiveFailures != 2 || len(s.pushes()) != 0 {
		t.Fatalf("after 2 empties: ok=%v row=%+v pushes=%d", ok, row, len(s.pushes()))
	}
	h.cycle()
	if _, ok := h.repo.get(1); ok {
		t.Error("third empty cycle must end the activity")
	}
	if p := s.pushes(); len(p) != 1 || p[0].Event != "end" {
		t.Errorf("want one end push, got %+v", p)
	}
}

func TestFetchErrorsCountAndSuccessResets(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) { return nil, errors.New("boom") }
	h.cycle()
	h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) { return nil, obaapi.ErrNotFound }
	h.cycle()
	if row, _ := h.repo.get(1); row.ConsecutiveFailures != 2 {
		t.Fatalf("transient and not-found must both count (spec §6.3): %+v", row)
	}
	h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
		return []obaapi.StopArrival{upcoming(5 * time.Minute)}, nil
	}
	h.cycle()
	if row, _ := h.repo.get(1); row.ConsecutiveFailures != 0 {
		t.Errorf("success must reset: %+v", row)
	}
}

func TestSendFailureLeavesRowAndLastPushedAt(t *testing.T) {
	s := &fakeSender{err: errors.New("gorush down")}
	h := newHarness(t, s, activity(1, "1_570"))
	h.cycle()
	row, ok := h.repo.get(1)
	if !ok || row.LastPushedAt != nil || row.ConsecutiveFailures != 0 {
		t.Errorf("send failure must not record a push or count a failure: ok=%v %+v", ok, row)
	}
}

func TestEndPushFailureStillDeletes(t *testing.T) {
	s := &fakeSender{err: errors.New("gorush down")}
	la := activity(1, "1_570")
	la.ExpiresAt = base
	h := newHarness(t, s, la)
	h.cycle()
	if _, ok := h.repo.get(1); ok {
		t.Error("row must be deleted even when the end push fails (spec §6.4)")
	}
}

func TestStoreOnlyModeExpiresWithoutSending(t *testing.T) {
	la := activity(1, "1_570")
	la.ExpiresAt = base
	h := newHarness(t, nil, la, activity(2, "1_571"))
	h.cycle()
	if _, ok := h.repo.get(1); ok {
		t.Error("expired row must be deleted in store-only mode")
	}
	if row, _ := h.repo.get(2); row.LastPushedAt != nil {
		t.Error("store-only mode must not record pushes")
	}
}

func TestRegionErrors(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.u.Regions = fakeRegions{regions: map[int64]regions.Region{}} // region gone
	h.cycle()
	if row, _ := h.repo.get(1); row.ConsecutiveFailures != 1 {
		t.Errorf("ErrNotFound region must count: %+v", row)
	}
	h.u.Regions = fakeRegions{err: errors.New("db locked")}
	h.cycle()
	if row, _ := h.repo.get(1); row.ConsecutiveFailures != 1 {
		t.Errorf("transient region error must not count: %+v", row)
	}
	if h.oba.count() != 0 {
		t.Error("no upstream call without a region")
	}
}

func TestSubscriptionsOnOneStopShareOneFetchPerCycle(t *testing.T) {
	s := &fakeSender{}
	b := activity(2, "1_570")
	b.PushToken = "push-b"
	h := newHarness(t, s, activity(1, "1_570"), b, activity(3, "1_999"))
	h.cycle()
	if h.oba.count() != 2 {
		t.Fatalf("two stops -> two fetches, got %d", h.oba.count())
	}
	if len(s.pushes()) != 3 {
		t.Errorf("every subscription pushes: %d", len(s.pushes()))
	}
	h.cycle() // 60s later: cache (55s) expired
	if h.oba.count() != 4 {
		t.Errorf("cache must expire after 55s: fetches = %d", h.oba.count())
	}
}

// The TTL is stamped when a fetch completes, so a stop fetched late in a
// long sweep would otherwise still be cached when the next cycle begins
// and push minute-old arrivals. Every cycle starts with a fresh cache.
func TestStopCacheResetsEveryCycle(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.cycle()
	h.u.CheckAll(context.Background()) // clock has NOT advanced: TTL still live
	if h.oba.count() != 2 {
		t.Errorf("a new cycle must refetch even inside the TTL: fetches = %d", h.oba.count())
	}
}

// The wire timestamp and the stored watermark are both whole seconds, so
// a sub-second advance of the clock is no advance at all to APNs.
func TestPushTimestampIsWholeSecondsAndAdvances(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	h.cycle()
	first := s.pushes()[0].Timestamp
	// Force a content change so the next cycle pushes inside the keepalive
	// window; the watermark stays at the whole-second first push.
	_, _ = h.repo.RecordPush(context.Background(), 1, 0, liveactivities.EmptyContentState(), first)
	h.clk.advance(700 * time.Millisecond)
	h.u.CheckAll(context.Background())
	p := s.pushes()
	if len(p) != 2 {
		t.Fatalf("pushes = %d", len(p))
	}
	if !p[1].Timestamp.Equal(first.Add(time.Second)) {
		t.Errorf("timestamp = %v, want %v (last+1s, not a same-second repeat)", p[1].Timestamp, first.Add(time.Second))
	}
	if p[1].Timestamp.Nanosecond() != 0 {
		t.Errorf("timestamp must be whole seconds: %v", p[1].Timestamp)
	}
}

func TestQueryWindowIsLookbackAndLookahead(t *testing.T) {
	s := &fakeSender{}
	h := newHarness(t, s, activity(1, "1_570"))
	var got obaapi.StopArrivalsQuery
	h.oba.fn = func(q obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) { got = q; return nil, nil }
	h.cycle()
	if got.StopID != "1_570" || got.MinutesBefore != liveactivities.LookbackMinutes || got.MinutesAfter != liveactivities.LookaheadMinutes {
		t.Errorf("query = %+v", got)
	}
}

func TestEndKeepsRowReRegisteredMidSweep(t *testing.T) {
	s := &fakeSender{}
	la := activity(1, "1_570")
	la.ExpiresAt = base
	h := newHarness(t, s, la)
	h.repo.reregisterAfterList = true
	h.cycle()
	row, ok := h.repo.get(1)
	if !ok {
		t.Fatal("a row re-registered after the sweep listed it must survive end()")
	}
	if row.Revision != 1 {
		t.Errorf("revision = %d, want 1 (the re-registration's)", row.Revision)
	}
	if p := s.pushes(); len(p) != 1 || p[0].Event != "end" {
		t.Errorf("end push still goes to the token the sweep saw: %+v", p)
	}
}

// TestOneFetchPerStopPerCycleAtTheStopCap (SC-03): the per-cycle stop cache
// must hold every distinct stop the caps admit, or rows on an early stop
// listed again late in the sweep are refetched (the old 1024-entry cache).
func TestOneFetchPerStopPerCycleAtTheStopCap(t *testing.T) {
	const stops = 1100
	var rows []liveactivities.LiveActivity
	for pass := range 2 {
		for i := range stops {
			id := int64(pass*stops + i + 1)
			la := activity(id, "stop-"+strconv.Itoa(i))
			la.PushToken = "push-" + strconv.FormatInt(id, 10)
			rows = append(rows, la)
		}
	}
	h := newHarness(t, nil, rows...)
	h.cycle()
	if got := h.oba.count(); got != stops {
		t.Fatalf("upstream fetches = %d for %d rows on %d stops; want %d", got, len(rows), stops, stops)
	}
}

type delayedRegionReads struct {
	fakeRegions
	calls atomic.Int64
}

func (r *delayedRegionReads) Get(ctx context.Context, id int64) (regions.Region, error) {
	r.calls.Add(1)
	// Model a database read that overlaps the other checks in this sweep.
	time.Sleep(20 * time.Millisecond)
	return r.fakeRegions.Get(ctx, id)
}

func TestConcurrentSubscriptionsShareRegionLookup(t *testing.T) {
	var rows []liveactivities.LiveActivity
	for id := int64(1); id <= 16; id++ {
		rows = append(rows, activity(id, "1_570"))
	}
	h := newHarness(t, nil, rows...)
	reads := &delayedRegionReads{fakeRegions: fakeRegions{regions: map[int64]regions.Region{1: {ID: 1}}}}
	h.u.Regions = reads
	h.cycle()
	if got := reads.calls.Load(); got != 1 {
		t.Errorf("region reads in first sweep = %d, want 1", got)
	}
	h.cycle()
	if got := reads.calls.Load(); got != 2 {
		t.Errorf("region reads across two sweeps = %d, want 2", got)
	}
}

// TestPushesRecordDeliveries: every update and end push records one row --
// submitted with the notif_id it carried and the push token's suffix, or
// errored with the transport's error -- and recording failures change
// nothing about the cycle.
func TestPushesRecordDeliveries(t *testing.T) {
	t.Run("update submitted", func(t *testing.T) {
		mem := &deliveriestest.Memory{}
		s := &fakeSender{}
		la := activity(1, "1_570")
		la.APNSSandbox = false
		h := newHarness(t, s, la)
		h.u.Deliveries = mem.Recorder(t)
		h.cycle()
		rows := mem.Rows()
		if len(rows) != 1 {
			t.Fatalf("rows = %+v, want one", rows)
		}
		r := rows[0]
		if r.RegionID != 1 || r.Kind != deliveries.KindLiveActivityUpdate || r.Platform != deliveries.PlatformIOS ||
			r.Status != deliveries.StatusSubmitted || r.TokenSuffix != "sh-1_570" || r.TokenHash != "" {
			t.Errorf("row = %+v", r)
		}
		if p := s.pushes(); len(p) != 1 || r.NotifID == "" || p[0].NotifID != r.NotifID {
			t.Errorf("row notif_id %q vs pushed %+v", r.NotifID, p)
		}
		if r.APNSEnvironment != "" {
			t.Errorf("delivery environment = %q, want unknown when the gateway default is unconfigured", r.APNSEnvironment)
		}
	})
	t.Run("update errored", func(t *testing.T) {
		mem := &deliveriestest.Memory{}
		h := newHarness(t, &fakeSender{err: errors.New("gorush down")}, activity(1, "1_570"))
		h.u.Deliveries = mem.Recorder(t)
		h.cycle()
		if rows := mem.Rows(); len(rows) != 1 || rows[0].Status != deliveries.StatusErrored || rows[0].ErrorMessage != "gorush down" {
			t.Fatalf("rows = %+v, want one errored update", rows)
		}
	})
	t.Run("end submitted", func(t *testing.T) {
		mem := &deliveriestest.Memory{}
		la := activity(1, "1_570")
		la.ExpiresAt = base
		la.APNSSandbox = true
		h := newHarness(t, &fakeSender{}, la)
		h.u.Deliveries = mem.Recorder(t)
		h.cycle()
		if rows := mem.Rows(); len(rows) != 1 || rows[0].Kind != deliveries.KindLiveActivityEnd ||
			rows[0].Status != deliveries.StatusSubmitted || rows[0].APNSEnvironment != deliveries.APNSSandbox {
			t.Fatalf("rows = %+v, want one submitted end", rows)
		}
	})
	t.Run("end errored still deletes", func(t *testing.T) {
		mem := &deliveriestest.Memory{}
		la := activity(1, "1_570")
		la.ExpiresAt = base
		h := newHarness(t, &fakeSender{err: errors.New("gorush down")}, la)
		h.u.Deliveries = mem.Recorder(t)
		h.cycle()
		if rows := mem.Rows(); len(rows) != 1 || rows[0].Kind != deliveries.KindLiveActivityEnd || rows[0].Status != deliveries.StatusErrored {
			t.Fatalf("rows = %+v, want one errored end", rows)
		}
		if _, ok := h.repo.get(1); ok {
			t.Error("row kept after an errored end push")
		}
	})
	t.Run("a failing store changes nothing", func(t *testing.T) {
		mem := &deliveriestest.Memory{Err: errors.New("database is locked")}
		h := newHarness(t, &fakeSender{}, activity(1, "1_570"))
		h.u.Deliveries = mem.Recorder(t)
		h.cycle()
		if row, _ := h.repo.get(1); row.LastPushedAt == nil {
			t.Error("the push was not recorded as pushed after a failed delivery write")
		}
	})
}

func TestUpdaterCancellationDoesNotCountFailureOrPush(t *testing.T) {
	t.Run("fetch canceled by signal cause skips failure streak", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		cause := errors.New("terminated signal received")
		s := &fakeSender{}
		h := newHarness(t, s, activity(1, "1_570"), activity(2, "1_570"))
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			cancel(cause)
			return nil, fmt.Errorf("oba: %w", cause)
		}
		h.clk.advance(time.Minute)
		h.u.CheckAll(ctx)
		for _, id := range []int64{1, 2} {
			if got, _ := h.repo.get(id); got.ConsecutiveFailures != 0 {
				t.Errorf("row %d ConsecutiveFailures = %d, want 0", id, got.ConsecutiveFailures)
			}
		}
		if len(s.pushes()) != 0 {
			t.Errorf("pushes = %d, want 0", len(s.pushes()))
		}
	})

	t.Run("canceled context stops cached follow-up pushes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := &fakeSender{}
		rows := make([]liveactivities.LiveActivity, 0, 20)
		for i := int64(1); i <= 20; i++ {
			rows = append(rows, activity(i, "1_570"))
		}
		h := newHarness(t, s, rows...)
		// Cancel right as the first stop fetch returns so queued errgroup
		// items and cache-hit followers see a canceled context.
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			cancel()
			return []obaapi.StopArrival{upcoming(5 * time.Minute)}, nil
		}
		h.clk.advance(time.Minute)
		h.u.CheckAll(ctx)
		if len(s.pushes()) != 0 {
			t.Errorf("pushes = %d, want 0 when context canceled on fetch", len(s.pushes()))
		}
		for i := int64(1); i <= 20; i++ {
			if got, _ := h.repo.get(i); got.ConsecutiveFailures != 0 {
				t.Errorf("row %d ConsecutiveFailures = %d, want 0", i, got.ConsecutiveFailures)
			}
		}
	})

	t.Run("deadline exceeded still counts failure", func(t *testing.T) {
		h := newHarness(t, &fakeSender{}, activity(1, "1_570"))
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			return nil, fmt.Errorf("oba: %w", context.DeadlineExceeded)
		}
		h.cycle()
		if got, _ := h.repo.get(1); got.ConsecutiveFailures != 1 {
			t.Errorf("ConsecutiveFailures = %d, want 1", got.ConsecutiveFailures)
		}
	})
}

func TestCanceledContextSkipsFailureEndAndRecordPush(t *testing.T) {
	t.Run("unrelated fetch error on canceled ctx skips countFailure and end", func(t *testing.T) {
		la := activity(1, "1_570")
		la.ConsecutiveFailures = liveactivities.MaxConsecutiveFailures - 1
		h := newHarness(t, &fakeSender{}, la)
		ctx, cancel := context.WithCancel(context.Background())
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			cancel()
			return nil, obaapi.ErrNotFound
		}

		h.u.CheckAll(ctx)

		if got := len(h.sender.pushes()); got != 0 {
			t.Errorf("pushes = %d, want 0 (canceled sweep must not send end push)", got)
		}
		got, ok := h.repo.get(1)
		if !ok {
			t.Fatal("activity deleted on canceled ctx; want retained")
		}
		if got.ConsecutiveFailures != liveactivities.MaxConsecutiveFailures-1 {
			t.Errorf("ConsecutiveFailures = %d, want unchanged at %d", got.ConsecutiveFailures, liveactivities.MaxConsecutiveFailures-1)
		}
	})

	t.Run("empty arrivals on canceled ctx skips countFailure", func(t *testing.T) {
		la := activity(1, "1_570")
		la.ConsecutiveFailures = 1
		h := newHarness(t, &fakeSender{}, la)
		ctx, cancel := context.WithCancel(context.Background())
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			cancel()
			return nil, nil
		}

		h.u.CheckAll(ctx)

		got, ok := h.repo.get(1)
		if !ok {
			t.Fatal("activity missing after canceled sweep")
		}
		if got.ConsecutiveFailures != 1 {
			t.Errorf("ConsecutiveFailures = %d, want unchanged at 1", got.ConsecutiveFailures)
		}
	})

	t.Run("valid fetch on canceled ctx skips ResetFailures, push, and RecordPush", func(t *testing.T) {
		la := activity(1, "1_570")
		la.ConsecutiveFailures = 1
		h := newHarness(t, &fakeSender{}, la)
		ctx, cancel := context.WithCancel(context.Background())
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			cancel()
			return []obaapi.StopArrival{upcoming(5 * time.Minute)}, nil
		}

		h.u.CheckAll(ctx)

		if got := len(h.sender.pushes()); got != 0 {
			t.Errorf("pushes = %d, want 0 after cancellation", got)
		}
		got, _ := h.repo.get(1)
		if got.ConsecutiveFailures != 1 {
			t.Errorf("ConsecutiveFailures = %d, want unchanged at 1", got.ConsecutiveFailures)
		}
		if got.LastPushedAt != nil {
			t.Errorf("LastPushedAt = %v, want nil", got.LastPushedAt)
		}
	})

	t.Run("pre-canceled ctx skips ending expired activity", func(t *testing.T) {
		la := activity(1, "1_570")
		la.ExpiresAt = base.Add(-time.Second)
		h := newHarness(t, &fakeSender{}, la)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		h.u.CheckAll(ctx)

		if got := len(h.sender.pushes()); got != 0 {
			t.Errorf("pushes = %d, want 0 on pre-canceled ctx", got)
		}
		if _, ok := h.repo.get(1); !ok {
			t.Error("expired activity deleted on pre-canceled ctx")
		}
	})
}

func TestReregisterMidSweepSkipsStaleOutcomes(t *testing.T) {
	t.Run("failure does not increment refreshed revision", func(t *testing.T) {
		h := newHarness(t, &fakeSender{}, activity(1, "1_570"))
		h.repo.reregisterAfterList = true
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			return nil, nil
		}
		h.cycle()
		got, _ := h.repo.get(1)
		if got.Revision != 1 || got.ConsecutiveFailures != 0 {
			t.Fatalf("refreshed row mutated on stale failure: %+v", got)
		}
	})

	t.Run("success does not reset failures or overwrite push on refreshed revision", func(t *testing.T) {
		la := activity(1, "1_570")
		la.ConsecutiveFailures = 2
		h := newHarness(t, &fakeSender{}, la)
		h.repo.reregisterAfterList = true
		h.cycle()
		got, _ := h.repo.get(1)
		if got.Revision != 1 || got.ConsecutiveFailures != 2 || got.LastPushedAt != nil || len(got.LastContentState.Arrivals) != 0 {
			t.Fatalf("refreshed row mutated on stale success: %+v", got)
		}
	})
}

func TestUpdaterUsesTimeAfterStopLookup(t *testing.T) {
	t.Run("departure already passed", func(t *testing.T) {
		sender := &fakeSender{}
		h := newHarness(t, sender, activity(1, "stop"))
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			h.clk.advance(3 * time.Second)
			early, later := upcoming(time.Second), upcoming(time.Minute)
			later.TripID = "another-trip"
			return []obaapi.StopArrival{early, later}, nil
		}
		h.u.CheckAll(t.Context())
		p := sender.pushes()
		if len(p) != 1 || p[0].Event != "update" {
			t.Fatalf("pushes = %+v, want one update", p)
		}
		state := p[0].ContentState.(liveactivities.ContentState)
		if len(state.Arrivals) != 1 || state.Arrivals[0].DepartureTime != base.Add(time.Minute).Unix() {
			t.Errorf("arrivals = %+v, want only the later trip", state.Arrivals)
		}
	})
	t.Run("activity expired", func(t *testing.T) {
		sender := &fakeSender{}
		la := activity(1, "stop")
		la.ExpiresAt = base.Add(time.Second)
		h := newHarness(t, sender, la)
		h.oba.fn = func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			h.clk.advance(3 * time.Second)
			return []obaapi.StopArrival{upcoming(time.Minute)}, nil
		}
		h.u.CheckAll(t.Context())
		if p := sender.pushes(); len(p) != 1 || p[0].Event != "end" {
			t.Errorf("pushes = %+v, want one end", p)
		}
		if _, ok := h.repo.get(1); ok {
			t.Error("expired activity still registered")
		}
	})
}

func TestUpdaterSkipsUpdatesFromObsoleteRegistrations(t *testing.T) {
	for _, change := range []string{"deleted", "moved to another stop"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t, &fakeSender{}, activity(1, "old-stop"))
			h.oba.fn = func(q obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
				if q.StopID == "old-stop" {
					h.repo.mu.Lock()
					if change == "deleted" {
						delete(h.repo.rows, 1)
					} else {
						current := h.repo.rows[1]
						current.StopID = "new-stop"
						current.Revision++
						h.repo.rows[1] = current
					}
					h.repo.mu.Unlock()
					return []obaapi.StopArrival{upcoming(5 * time.Minute)}, nil
				}
				return []obaapi.StopArrival{upcoming(12 * time.Minute)}, nil
			}

			h.cycle()
			if sent := h.sender.pushes(); len(sent) != 0 {
				t.Fatalf("sent %d update(s) for an obsolete registration", len(sent))
			}
			h.cycle()
			if change == "moved to another stop" {
				sent := h.sender.pushes()
				if len(sent) != 1 || h.oba.count() != 2 {
					t.Fatalf("next cycle sent %d updates after %d fetches, want one update after two fetches", len(sent), h.oba.count())
				}
			}
		})
	}
}
