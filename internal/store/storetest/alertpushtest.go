package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// Literals repeated across the alert-push suite: the seeded alert's body,
// and the two failure formats every fixture step shares.
const (
	pushAlertBody    = "Buses skip 3rd Ave."
	cancelFailFmt    = "Cancel: %v"
	recordFailureFmt = "RecordFailure: %v"
)

type newAlertPushStoreFunc func(*testing.T) (alertpush.Repository, alerts.Repository, regions.Repository)

// RunAlertPushRepository exercises an alertpush.Repository against the
// contract the dispatcher, admin API, and feedback webhook depend on.
func RunAlertPushRepository(t *testing.T, newStore newAlertPushStoreFunc) {
	t.Helper()
	t.Run("CreateGetRoundTrip", func(t *testing.T) { testAlertPushCreateGetRoundTrip(t, newStore) })
	t.Run("CreateRejectsInFlightDuplicate", func(t *testing.T) { testAlertPushCreateRejectsInFlight(t, newStore) })
	t.Run("ListByAlertNewestFirst", func(t *testing.T) { testAlertPushListByAlert(t, newStore) })
	t.Run("ClaimTakesQueuedAndStuckOnly", func(t *testing.T) { testAlertPushClaim(t, newStore) })
	t.Run("AdvanceCursorIsConditional", func(t *testing.T) { testAlertPushAdvanceCursor(t, newStore) })
	t.Run("RecordFailureDedupsAndCounts", func(t *testing.T) { testAlertPushRecordFailure(t, newStore) })
	t.Run("RecordFailureIsBounded", func(t *testing.T) { testAlertPushRecordFailureBounded(t, newStore) })
	t.Run("CountReachingAllSince", func(t *testing.T) { testAlertPushCountReachingAllSince(t, newStore) })
	t.Run("CreateRegionalLimit", func(t *testing.T) { testAlertPushCreateRegionalLimit(t, newStore) })
	t.Run("CreateRegionalLimitConcurrent", func(t *testing.T) { testAlertPushCreateRegionalLimitConcurrent(t, newStore) })
	t.Run("CreateNonPositiveLimitMeansNoCap", func(t *testing.T) { testAlertPushCreateNonPositiveLimit(t, newStore) })
	t.Run("RecordAttemptAndMarkCompleted", func(t *testing.T) { testAlertPushAttemptsAndCompletion(t, newStore) })
	t.Run("CancelTransitions", func(t *testing.T) { testAlertPushCancel(t, newStore) })
	t.Run("CascadesWithAlert", func(t *testing.T) { testAlertPushCascade(t, newStore) })
	t.Run("ListByRegionNewestFirst", func(t *testing.T) { testAlertPushListByRegion(t, newStore) })
}

// testAlertPushListByRegion: a region's pushes across every alert, newest
// first, offset-paged, with failure reasons attached, and counted; another
// region's pushes never appear.
func testAlertPushListByRegion(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a1 := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	a2 := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	foreign := seedPushAlert(t, alertsRepo, regionsRepo, 2)
	first := createPush(t, repo, a1, base)
	completePush(t, repo, first.ID)
	setDeviceCount(t, repo, first.ID, 5, base)
	if _, err := repo.RecordFailure(ctx, first.ID, "tok-1", "BadDeviceToken", base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	second := createPush(t, repo, a2, base.Add(time.Minute))
	third := createPush(t, repo, a1, base.Add(2*time.Minute))
	createPush(t, repo, foreign, base.Add(3*time.Minute))

	page, total, err := repo.ListByRegionWithCount(ctx, 1, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("ListByRegionWithCount(1) total = %d, want 3", total)
	}
	if got := idsOf(page); fmt.Sprint(got) != fmt.Sprint([]int64{third.ID, second.ID}) {
		t.Fatalf("first page = %v, want [%d %d]", got, third.ID, second.ID)
	}
	page, total, err = repo.ListByRegionWithCount(ctx, 1, 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(page) != 1 || page[0].ID != first.ID {
		t.Fatalf("second page = (%v, %d), want ([%d], 3)", idsOf(page), total, first.ID)
	}
	if len(page[0].FailureReasons) != 1 || page[0].FailureReasons[0].Reason != "BadDeviceToken" {
		t.Errorf("failure reasons = %+v, want one BadDeviceToken", page[0].FailureReasons)
	}
	empty, emptyTotal, err := repo.ListByRegionWithCount(ctx, 3, 10, 0)
	if err != nil || emptyTotal != 0 || len(empty) != 0 {
		t.Fatalf("ListByRegionWithCount(3) = (%+v, %d, %v); want empty, 0", empty, emptyTotal, err)
	}
}

// seedPushAlert creates a region and an alert to hang pushes on.
func seedPushAlert(t *testing.T, alertsRepo alerts.Repository, regionsRepo regions.Repository, regionID int64) alerts.Alert {
	t.Helper()
	putStoretestRegion(t, regionsRepo, regionID)
	a, err := alertsRepo.Create(context.Background(), alerts.NewAlert{
		RegionID: regionID, AgencyID: "1", HeaderText: "Route 44 detour",
		DescriptionText: pushAlertBody, Cause: "CONSTRUCTION", Effect: "DETOUR",
		Severity: "WARNING", StartTime: base,
	}, base)
	if err != nil {
		t.Fatalf("create alert: %v", err)
	}
	return a
}

func newPushFor(a alerts.Alert) alertpush.NewPush {
	return alertpush.NewPush{AlertID: a.ID, RegionID: a.RegionID, Audience: alertpush.AudienceAll,
		Messages: alertpush.Messages{"en": {Title: "Route 44 detour", Body: pushAlertBody}, "es": {Title: "Desvío", Body: pushAlertBody}}}
}

// idsOf projects a push slice down to its ids, so an ordering assertion can
// report what it actually got.
func idsOf(ps []alertpush.Push) []int64 {
	out := make([]int64, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

// createPush creates one push for a and fails the test if the repository
// refuses -- the fixture path, not an assertion.
// setDeviceCount records the audience size the dispatcher writes at send
// start; RecordFailure never counts more failures than this (SC-11).
func setDeviceCount(t *testing.T, repo alertpush.Repository, id, n int64, now time.Time) {
	t.Helper()
	if err := repo.SetDeviceCount(context.Background(), id, n, now); err != nil {
		t.Fatalf("SetDeviceCount: %v", err)
	}
}

func createPush(t *testing.T, repo alertpush.Repository, a alerts.Alert, now time.Time) alertpush.Push {
	t.Helper()
	p, err := repo.Create(context.Background(), newPushFor(a), 0, now)
	if err != nil {
		t.Fatalf("Create push for alert %d: %v", a.ID, err)
	}
	return p
}

// getPush reads one push back, failing the test on any error.
func getPush(t *testing.T, repo alertpush.Repository, id int64) alertpush.Push {
	t.Helper()
	p, err := repo.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get(%d): %v", id, err)
	}
	return p
}

// claimPushes runs one dispatcher claim, failing the test on any error.
func claimPushes(t *testing.T, repo alertpush.Repository, now, stuckBefore time.Time) []alertpush.Push {
	t.Helper()
	claimed, err := repo.Claim(context.Background(), now, stuckBefore)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	return claimed
}

// completePush drives one queued push all the way to sent, which is the only
// way a test frees an alert's in-flight slot without canceling: Claim moves
// it to sending, MarkCompleted stamps the terminal status.
func completePush(t *testing.T, repo alertpush.Repository, id int64) {
	t.Helper()
	claimPushes(t, repo, base, base)
	ok, err := repo.MarkCompleted(context.Background(), id, alertpush.StatusSent, "", base)
	if err != nil {
		t.Fatalf("completePush(%d): MarkCompleted: %v", id, err)
	}
	if !ok {
		t.Fatalf("completePush(%d): MarkCompleted = false, want true", id)
	}
}

// advanceCursor runs one AdvanceCursor call, failing the test on a
// repository error and returning only the conditional-update verdict, which
// is what every assertion in the suite is actually about.
func advanceCursor(t *testing.T, repo alertpush.Repository, id, prev, next, submitted int64, now time.Time) bool {
	t.Helper()
	ok, err := repo.AdvanceCursor(context.Background(), id, prev, next, submitted, now)
	if err != nil {
		t.Fatalf("AdvanceCursor(%d: %d->%d): %v", id, prev, next, err)
	}
	return ok
}

// recordAttempt records one failed send attempt, failing the test on a
// repository error and returning the new attempt count.
func recordAttempt(t *testing.T, repo alertpush.Repository, id int64, errMsg string, now time.Time) int64 {
	t.Helper()
	n, err := repo.RecordAttempt(context.Background(), id, errMsg, now)
	if err != nil {
		t.Fatalf("RecordAttempt(%d, %q): %v", id, errMsg, err)
	}
	return n
}

// markCompleted attempts one terminal transition, failing the test on a
// repository error and returning whether the row moved.
func markCompleted(t *testing.T, repo alertpush.Repository, id int64, status alertpush.Status, lastError string, now time.Time) bool {
	t.Helper()
	ok, err := repo.MarkCompleted(context.Background(), id, status, lastError, now)
	if err != nil {
		t.Fatalf("MarkCompleted(%d, %s): %v", id, status, err)
	}
	return ok
}

func testAlertPushCreateGetRoundTrip(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)

	created := createPush(t, repo, a, base)
	got := getPush(t, repo, created.ID)
	if got.Status != alertpush.StatusQueued || got.Audience != alertpush.AudienceAll || got.AlertID != a.ID || got.RegionID != 1 {
		t.Errorf("round trip = %+v", got)
	}
	if got.Messages["es"].Title != "Desvío" {
		t.Errorf("Messages not round-tripped: %+v", got.Messages)
	}
	if !got.CreatedAt.Equal(base) || !got.UpdatedAt.Equal(base) || got.StartedAt != nil || got.CompletedAt != nil {
		t.Errorf("timestamps = created %v updated %v started %v completed %v", got.CreatedAt, got.UpdatedAt, got.StartedAt, got.CompletedAt)
	}
	if got.BatchCursor != 0 || got.DeviceCount != 0 || got.SubmittedCount != 0 || got.FailedCount != 0 || got.Attempts != 0 || got.LastError != "" {
		t.Errorf("counters on a fresh push = %+v, want all zero", got)
	}
	if len(got.FailureReasons) != 0 {
		t.Errorf("FailureReasons = %v, want empty", got.FailureReasons)
	}
	if _, err := repo.Get(ctx, 999); !errors.Is(err, alertpush.ErrNotFound) {
		t.Errorf("Get(999) = %v, want ErrNotFound", err)
	}
}

func testAlertPushCreateRejectsInFlight(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	first := createPush(t, repo, a, base)

	inflight, inflightErr := repo.InFlightForAlert(ctx, a.ID)
	if inflightErr != nil || !inflight {
		t.Fatalf("InFlightForAlert = %v, %v; want true", inflight, inflightErr)
	}
	if _, err := repo.Create(ctx, newPushFor(a), 0, base); !errors.Is(err, alertpush.ErrInFlight) {
		t.Errorf("second Create = %v, want ErrInFlight", err)
	}
	if err := repo.Cancel(ctx, first.ID, base.Add(time.Minute)); err != nil {
		t.Fatalf(cancelFailFmt, err)
	}
	inflight, inflightErr = repo.InFlightForAlert(ctx, a.ID)
	if inflightErr != nil {
		t.Fatalf("InFlightForAlert after cancel: %v", inflightErr)
	}
	if inflight {
		t.Error("InFlightForAlert after cancel = true, want false")
	}
	if _, err := repo.Create(ctx, newPushFor(a), 0, base.Add(2*time.Minute)); err != nil {
		t.Errorf("Create after cancel: %v, want success (terminal pushes do not block)", err)
	}
}

func testAlertPushListByAlert(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	b := seedPushAlert(t, alertsRepo, regionsRepo, 2)

	p1 := createPush(t, repo, a, base)
	completePush(t, repo, p1.ID)
	p2 := createPush(t, repo, a, base.Add(time.Minute))
	createPush(t, repo, b, base)
	setDeviceCount(t, repo, p2.ID, 1, base.Add(time.Minute))

	if _, err := repo.RecordFailure(ctx, p2.ID, "tok", "Unregistered", base); err != nil {
		t.Fatalf(recordFailureFmt, err)
	}
	list, listErr := repo.ListByAlert(ctx, a.ID)
	if listErr != nil {
		t.Fatalf("ListByAlert: %v", listErr)
	}
	if len(list) != 2 || list[0].ID != p2.ID || list[1].ID != p1.ID {
		t.Fatalf("ListByAlert ids = %v, want [%d %d] (newest first, alert-scoped)", idsOf(list), p2.ID, p1.ID)
	}
	if len(list[0].FailureReasons) != 1 || list[0].FailureReasons[0].Reason != "Unregistered" {
		t.Errorf("ListByAlert must attach FailureReasons per row: %+v", list[0].FailureReasons)
	}
	if len(list[1].FailureReasons) != 0 {
		t.Errorf("push with no failures = %+v, want empty FailureReasons", list[1].FailureReasons)
	}
	empty, emptyErr := repo.ListByAlert(ctx, 999)
	if emptyErr != nil || len(empty) != 0 {
		t.Errorf("ListByAlert(999) = %v, %v; want empty, nil", idsOf(empty), emptyErr)
	}
}

func testAlertPushClaim(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	b := seedPushAlert(t, alertsRepo, regionsRepo, 2)
	c := seedPushAlert(t, alertsRepo, regionsRepo, 3)

	queued := createPush(t, repo, a, base)
	fresh := createPush(t, repo, b, base)
	stale := createPush(t, repo, c, base)

	// Put all three into sending at updated_at = base, then re-queue one by
	// canceling and recreating so the claim below sees one queued row.
	claimPushes(t, repo, base, base.Add(-time.Hour))
	if err := repo.Cancel(ctx, queued.ID, base); err != nil {
		t.Fatalf(cancelFailFmt, err)
	}
	queued = createPush(t, repo, a, base.Add(time.Minute))
	// Touch `fresh` so it is not stuck.
	if err := repo.SetDeviceCount(ctx, fresh.ID, 1, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("SetDeviceCount: %v", err)
	}
	// A failure on `stale` gives the FailureReasons assertion below something
	// to find if Claim ever starts attaching the rollup.
	setDeviceCount(t, repo, stale.ID, 1, base)
	if _, err := repo.RecordFailure(ctx, stale.ID, "tok", "Unregistered", base); err != nil {
		t.Fatalf(recordFailureFmt, err)
	}

	now := base.Add(21 * time.Minute)
	claimed := claimPushes(t, repo, now, now.Add(-alertpush.StuckAfter))
	got := idsOf(claimed)
	if len(got) != 2 || got[0] != stale.ID || got[1] != queued.ID {
		t.Fatalf("Claim ids = %v, want [%d %d] (queued + stuck, ascending; fresh sending row untouched)", got, stale.ID, queued.ID)
	}
	for _, p := range claimed {
		if p.Status != alertpush.StatusSending || p.StartedAt == nil || !p.UpdatedAt.Equal(now) {
			t.Errorf("claimed %d = status %s started %v updated %v", p.ID, p.Status, p.StartedAt, p.UpdatedAt)
		}
		// Claim is the dispatcher's hot path: it does not pay for the
		// per-row failure rollup that Get and ListByAlert attach.
		if len(p.FailureReasons) != 0 {
			t.Errorf("claimed %d FailureReasons = %v, want empty (Claim does not attach them)", p.ID, p.FailureReasons)
		}
	}
	// stale's original started_at (base) survives a reclaim.
	if reclaimed := getPush(t, repo, stale.ID); reclaimed.StartedAt == nil || !reclaimed.StartedAt.Equal(base) {
		t.Errorf("reclaimed started_at = %v, want %v (preserved)", reclaimed.StartedAt, base)
	}
	// The untouched sending row kept its own updated_at, and SetDeviceCount
	// actually wrote the audience size the dispatcher reports.
	if untouched := getPush(t, repo, fresh.ID); !untouched.UpdatedAt.Equal(base.Add(20*time.Minute)) || untouched.DeviceCount != 1 {
		t.Errorf("fresh sending row updated_at = %v device_count = %d, want %v and 1 (not claimed)",
			untouched.UpdatedAt, untouched.DeviceCount, base.Add(20*time.Minute))
	}
	// An unknown push is reported, never silently ignored.
	if err := repo.SetDeviceCount(ctx, 999, 1, base); !errors.Is(err, alertpush.ErrNotFound) {
		t.Errorf("SetDeviceCount(999) = %v, want ErrNotFound", err)
	}
	// Nothing left to claim right away.
	if again := claimPushes(t, repo, now, now.Add(-alertpush.StuckAfter)); len(again) != 0 {
		t.Errorf("second Claim = %v, want empty", idsOf(again))
	}
}

func testAlertPushAdvanceCursor(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	p := createPush(t, repo, a, base)

	// Not sending yet: refused.
	if advanceCursor(t, repo, p.ID, 0, 10, 5, base) {
		t.Fatal("AdvanceCursor on queued = true, want false")
	}
	claimPushes(t, repo, base, base)

	if !advanceCursor(t, repo, p.ID, 0, 10, 5, base.Add(time.Second)) {
		t.Fatal("AdvanceCursor(0->10) = false, want true")
	}
	// Wrong previous cursor: refused, nothing changes.
	if advanceCursor(t, repo, p.ID, 0, 20, 5, base.Add(2*time.Second)) {
		t.Fatal("AdvanceCursor with stale prev = true, want false")
	}
	if !advanceCursor(t, repo, p.ID, 10, 20, 7, base.Add(3*time.Second)) {
		t.Fatal("AdvanceCursor(10->20) = false, want true")
	}
	got := getPush(t, repo, p.ID)
	if got.BatchCursor != 20 || got.SubmittedCount != 12 || !got.UpdatedAt.Equal(base.Add(3*time.Second)) {
		t.Errorf("after advances: cursor %d submitted %d updated %v", got.BatchCursor, got.SubmittedCount, got.UpdatedAt)
	}

	// A committed page resets the failure streak (design spec section 2.6).
	recordAttempt(t, repo, p.ID, "blip", base.Add(3*time.Second))
	if !advanceCursor(t, repo, p.ID, 20, 25, 1, base.Add(4*time.Second)) {
		t.Fatal("AdvanceCursor(20->25) = false, want true")
	}
	if got = getPush(t, repo, p.ID); got.Attempts != 0 || got.LastError != "" {
		t.Errorf("after progress: attempts %d last_error %q, want 0 and empty", got.Attempts, got.LastError)
	}

	// Canceled mid-send: refused, and the cursor stands.
	if err := repo.Cancel(ctx, p.ID, base.Add(4*time.Second)); err != nil {
		t.Fatalf(cancelFailFmt, err)
	}
	if advanceCursor(t, repo, p.ID, 25, 30, 1, base.Add(5*time.Second)) {
		t.Error("AdvanceCursor after cancel = true, want false")
	}
	if got = getPush(t, repo, p.ID); got.BatchCursor != 25 {
		t.Errorf("cursor after a refused advance = %d, want 25 (unchanged)", got.BatchCursor)
	}
}

func testAlertPushRecordFailure(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	p := createPush(t, repo, a, base)
	setDeviceCount(t, repo, p.ID, 10, base)

	for i, c := range []struct {
		token, reason string
		wantNew       bool
	}{
		{"t1", "Unregistered", true},
		{"t1", "Unregistered", false}, // replay
		{"t2", "BadDeviceToken", true},
		{"t3", "Unregistered", true},
	} {
		isNew, failErr := repo.RecordFailure(ctx, p.ID, c.token, c.reason, base.Add(time.Duration(i)*time.Second))
		if failErr != nil || isNew != c.wantNew {
			t.Errorf("RecordFailure #%d = %v, %v; want %v", i, isNew, failErr, c.wantNew)
		}
	}
	got := getPush(t, repo, p.ID)
	if got.FailedCount != 3 {
		t.Errorf("FailedCount = %d, want 3 (replay not double-counted)", got.FailedCount)
	}
	// updated_at means "the dispatcher last touched this row", and Claim reads
	// it to decide a send is stuck. Webhook feedback for an already-submitted
	// page must not restamp it, or a trickle of bounces would push a stalled
	// send's reclaim out indefinitely (design spec §2.6).
	if !got.UpdatedAt.Equal(base) {
		t.Errorf("UpdatedAt = %v, want %v (RecordFailure must not touch the dispatcher's stuck clock)", got.UpdatedAt, base)
	}
	want := []alertpush.FailureReason{{Reason: "Unregistered", Count: 2}, {Reason: "BadDeviceToken", Count: 1}}
	if len(got.FailureReasons) != 2 || got.FailureReasons[0] != want[0] || got.FailureReasons[1] != want[1] {
		t.Errorf("FailureReasons = %v, want %v (by count desc)", got.FailureReasons, want)
	}
	if _, err := repo.RecordFailure(ctx, 999, "t", "x", base); err == nil {
		t.Error("RecordFailure(unknown push) error = nil, want error (FK)")
	}
	// The sqlite adapter test additionally opens the raw database and asserts
	// that alert_push_failures.token_sha256 never holds a plaintext token --
	// see TestAlertPushFailuresStoreOnlyHashes.
}

func testAlertPushAttemptsAndCompletion(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	p := createPush(t, repo, a, base)
	claimPushes(t, repo, base, base)

	if n := recordAttempt(t, repo, p.ID, "gorush: 502", base.Add(time.Second)); n != 1 {
		t.Fatalf("RecordAttempt = %d, want 1", n)
	}
	if n := recordAttempt(t, repo, p.ID, "gorush: 503", base.Add(2*time.Second)); n != 2 {
		t.Errorf("second RecordAttempt = %d, want 2", n)
	}
	if _, err := repo.RecordAttempt(ctx, 999, "gorush: 502", base.Add(time.Second)); !errors.Is(err, alertpush.ErrNotFound) {
		t.Errorf("RecordAttempt(999) = %v, want ErrNotFound", err)
	}
	got := getPush(t, repo, p.ID)
	if got.LastError != "gorush: 503" || got.Attempts != 2 || !got.UpdatedAt.Equal(base.Add(2*time.Second)) {
		t.Errorf("after attempts: %+v", got)
	}

	// Only a terminal status completes a push: a caller bug must never move a
	// sending row back to queued with completed_at stamped.
	if markCompleted(t, repo, p.ID, alertpush.StatusQueued, "", base.Add(3*time.Second)) {
		t.Error("MarkCompleted(queued) = true, want false")
	}
	if still := getPush(t, repo, p.ID); still.Status != alertpush.StatusSending || still.CompletedAt != nil {
		t.Errorf("after a refused MarkCompleted: status %s completed %v, want sending and nil", still.Status, still.CompletedAt)
	}

	if !markCompleted(t, repo, p.ID, alertpush.StatusSent, "", base.Add(3*time.Second)) {
		t.Fatal("MarkCompleted = false, want true")
	}
	got = getPush(t, repo, p.ID)
	if got.Status != alertpush.StatusSent || got.CompletedAt == nil || !got.CompletedAt.Equal(base.Add(3*time.Second)) || got.LastError != "" {
		t.Errorf("after MarkCompleted: %+v", got)
	}
	// Terminal rows are never re-completed.
	if markCompleted(t, repo, p.ID, alertpush.StatusFailed, "late", base.Add(4*time.Second)) {
		t.Error("MarkCompleted on sent row = true, want false")
	}
	// A queued (not sending) row is not completable either.
	q := createPush(t, repo, a, base.Add(5*time.Second))
	if markCompleted(t, repo, q.ID, alertpush.StatusFailed, "x", base.Add(6*time.Second)) {
		t.Error("MarkCompleted on queued row = true, want false")
	}
}

func testAlertPushCancel(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	p := createPush(t, repo, a, base)

	if err := repo.Cancel(ctx, p.ID, base.Add(time.Second)); err != nil {
		t.Fatalf("Cancel queued: %v", err)
	}
	got := getPush(t, repo, p.ID)
	if got.Status != alertpush.StatusCanceled || got.CompletedAt == nil {
		t.Errorf("after cancel: %+v", got)
	}
	if err := repo.Cancel(ctx, p.ID, base.Add(2*time.Second)); !errors.Is(err, alertpush.ErrTerminal) {
		t.Errorf("Cancel twice = %v, want ErrTerminal", err)
	}
	if err := repo.Cancel(ctx, 999, base); !errors.Is(err, alertpush.ErrNotFound) {
		t.Errorf("Cancel(999) = %v, want ErrNotFound", err)
	}
	// Sending rows cancel too (the dispatcher yields at its next cursor advance).
	p2 := createPush(t, repo, a, base.Add(3*time.Second))
	claimPushes(t, repo, base.Add(3*time.Second), base)
	if err := repo.Cancel(ctx, p2.ID, base.Add(4*time.Second)); err != nil {
		t.Errorf("Cancel sending: %v", err)
	}
}

func testAlertPushCascade(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	p := createPush(t, repo, a, base)
	setDeviceCount(t, repo, p.ID, 1, base)

	if _, err := repo.RecordFailure(ctx, p.ID, "t", "Unregistered", base); err != nil {
		t.Fatalf(recordFailureFmt, err)
	}
	if err := alertsRepo.Delete(ctx, a.ID); err != nil {
		t.Fatalf("Delete alert: %v", err)
	}
	if _, err := repo.Get(ctx, p.ID); !errors.Is(err, alertpush.ErrNotFound) {
		t.Errorf("Get after alert delete = %v, want ErrNotFound (cascade)", err)
	}
}

// testAlertPushRecordFailureBounded pins SC-11's accounting bounds. The
// feedback webhook is the one place an outside caller writes these rows, so
// failed_count never exceeds the audience the push actually went to
// (device_count), and feedback for a push that completed more than
// alertpush.FeedbackWindow ago is ignored rather than counted. Both refusals
// are (false, nil): gorush fires once and never retries, so they are not
// errors.
func testAlertPushRecordFailureBounded(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	p := createPush(t, repo, a, base)

	// Before the dispatcher records an audience, nothing can be counted.
	if isNew, err := repo.RecordFailure(ctx, p.ID, "early", "Unregistered", base); err != nil || isNew {
		t.Errorf("RecordFailure before SetDeviceCount = %v, %v; want false, nil", isNew, err)
	}
	setDeviceCount(t, repo, p.ID, 2, base)
	for i, tok := range []string{"t1", "t2", "t3", "t4"} {
		isNew, err := repo.RecordFailure(ctx, p.ID, tok, "Unregistered", base)
		if err != nil || isNew != (i < 2) {
			t.Errorf("RecordFailure %s = %v, %v; want %v, nil", tok, isNew, err, i < 2)
		}
	}
	if got := getPush(t, repo, p.ID); got.FailedCount != 2 || len(got.FailureReasons) != 1 || got.FailureReasons[0].Count != 2 {
		t.Errorf("after 4 distinct bounces on a 2-device push: failed_count = %d, reasons = %v; want 2 and one row of 2",
			got.FailedCount, got.FailureReasons)
	}

	// Staleness: a completed push accepts feedback inside the window only.
	b := seedPushAlert(t, alertsRepo, regionsRepo, 2)
	q := createPush(t, repo, b, base)
	setDeviceCount(t, repo, q.ID, 10, base)
	claimPushes(t, repo, base, base.Add(-time.Hour))
	markCompleted(t, repo, q.ID, alertpush.StatusSent, "", base)
	if isNew, err := repo.RecordFailure(ctx, q.ID, "late-ok", "Unregistered", base.Add(alertpush.FeedbackWindow-time.Second)); err != nil || !isNew {
		t.Errorf("feedback inside the window = %v, %v; want true, nil", isNew, err)
	}
	if isNew, err := repo.RecordFailure(ctx, q.ID, "too-late", "Unregistered", base.Add(alertpush.FeedbackWindow+time.Second)); err != nil || isNew {
		t.Errorf("feedback past the window = %v, %v; want false, nil", isNew, err)
	}
	if got := getPush(t, repo, q.ID); got.FailedCount != 1 {
		t.Errorf("failed_count after one in-window and one stale bounce = %d, want 1", got.FailedCount)
	}
}

// testAlertPushCountReachingAllSince backs the SC-27 region cap: "all"
// pushes in the region at or after since, minus failed/canceled pushes that
// never submitted a batch. Test-audience pushes and other regions never count.
func testAlertPushCountReachingAllSince(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	b := seedPushAlert(t, alertsRepo, regionsRepo, 2)

	old := createPush(t, repo, a, base.Add(-2*time.Hour))
	claimPushes(t, repo, base.Add(-2*time.Hour), base.Add(-3*time.Hour))
	advanceCursor(t, repo, old.ID, 0, 1, 1, base.Add(-2*time.Hour))
	markCompleted(t, repo, old.ID, alertpush.StatusSent, "", base.Add(-2*time.Hour))

	unsent := createPush(t, repo, a, base)
	if err := repo.Cancel(ctx, unsent.ID, base); err != nil {
		t.Fatalf(cancelFailFmt, err)
	}
	createPush(t, repo, a, base.Add(time.Minute)) // queued: counts
	if _, err := repo.Create(ctx, alertpush.NewPush{AlertID: b.ID, RegionID: b.RegionID, Audience: alertpush.AudienceTest,
		Messages: alertpush.Messages{"en": {Title: "t", Body: "b"}}}, 0, base); err != nil {
		t.Fatalf("Create test push: %v", err)
	}

	n, err := repo.CountReachingAllSince(ctx, a.RegionID, base.Add(-time.Hour))
	if err != nil {
		t.Fatalf("CountReachingAllSince: %v", err)
	}
	if n != 1 {
		t.Errorf("CountReachingAllSince = %d, want 1 (the queued push; not the old one, the unsent cancel, or a test push)", n)
	}
	if n, err = repo.CountReachingAllSince(ctx, a.RegionID, base.Add(-3*time.Hour)); err != nil || n != 2 {
		t.Errorf("CountReachingAllSince over 3h = %d, %v; want 2", n, err)
	}
}

// testAlertPushCreateRegionalLimit verifies that alert pushes are created below
// the regional limit, rejected when the limit is reached, and rejected as in-flight
// duplicates regardless of the regional limit.
func testAlertPushCreateRegionalLimit(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	b := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	if _, err := repo.Create(ctx, newPushFor(a), 1, base); err != nil {
		t.Fatalf("Create below limit: %v", err)
	}
	if _, err := repo.Create(ctx, newPushFor(b), 1, base.Add(time.Minute)); !errors.Is(err, alertpush.ErrCooldown) {
		t.Errorf("Create at limit = %v, want ErrCooldown", err)
	}
	if _, err := repo.Create(ctx, newPushFor(a), 1, base.Add(2*time.Minute)); !errors.Is(err, alertpush.ErrInFlight) {
		t.Errorf("Create duplicate = %v, want ErrInFlight", err)
	}
}

func testAlertPushCreateRegionalLimitConcurrent(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	targets := []alerts.Alert{
		seedPushAlert(t, alertsRepo, regionsRepo, 1),
		seedPushAlert(t, alertsRepo, regionsRepo, 1),
	}

	const limit = 1
	start := make(chan struct{})
	errs := make(chan error, len(targets))
	var wg sync.WaitGroup
	for _, a := range targets {
		wg.Add(1)
		go func(a alerts.Alert) {
			defer wg.Done()
			<-start
			_, err := repo.Create(ctx, newPushFor(a), limit, base)
			errs <- err
		}(a)
	}
	close(start)
	wg.Wait()
	close(errs)

	var created, cooldown int
	for err := range errs {
		switch {
		case err == nil:
			created++
		case errors.Is(err, alertpush.ErrCooldown):
			cooldown++
		default:
			t.Fatalf("unexpected Create error: %v", err)
		}
	}
	if created != 1 || cooldown != 1 {
		t.Fatalf("created = %d, cooldown = %d; want 1 each", created, cooldown)
	}
}

// testAlertPushCreateNonPositiveLimit verifies that limit <= 0 disables the
// regional hourly limit while still enforcing one in-flight push per alert.
func testAlertPushCreateNonPositiveLimit(t *testing.T, newStore newAlertPushStoreFunc) {
	repo, alertsRepo, regionsRepo := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, alertsRepo, regionsRepo, 1)
	b := seedPushAlert(t, alertsRepo, regionsRepo, 1)

	if _, err := repo.Create(ctx, newPushFor(a), 0, base); err != nil {
		t.Fatalf("Create(limit=0): %v", err)
	}
	if _, err := repo.Create(ctx, newPushFor(a), -1, base.Add(time.Minute)); !errors.Is(err, alertpush.ErrInFlight) {
		t.Errorf("Create(in-flight, limit=-1) = %v, want ErrInFlight", err)
	}
	if _, err := repo.Create(ctx, newPushFor(b), -1, base.Add(2*time.Minute)); err != nil {
		t.Fatalf("Create(second alert, limit=-1): %v", err)
	}
}
