package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/regions"
)

type newLiveActivityStoreFunc func(*testing.T) (liveactivities.Repository, regions.Repository)

// RunLiveActivityRepository exercises a liveactivities.Repository against
// the behavioral contract every engine must satisfy.
func RunLiveActivityRepository(t *testing.T, newStore newLiveActivityStoreFunc) {
	t.Helper()
	t.Run("UpsertInsertsAndRoundTrips", func(t *testing.T) { testLAUpsertInserts(t, newStore) })
	t.Run("UpsertUpdatesRegistrationAndPreservesBookkeeping", func(t *testing.T) { testLAUpsertUpdates(t, newStore) })
	t.Run("UpsertExpiredRowKeepsTokenAndExpiry", func(t *testing.T) { testLAUpsertExpiredKeepsTokenAndExpiry(t, newStore) })
	t.Run("UpsertIsRegionScoped", func(t *testing.T) { testLAUpsertRegionScoped(t, newStore) })
	t.Run("DeleteByTokenReports204Contract", func(t *testing.T) { testLADeleteByToken(t, newStore) })
	t.Run("DeleteByPushTokenCountsRows", func(t *testing.T) { testLADeleteByPushToken(t, newStore) })
	t.Run("FailureCounterIncrementsAndResets", func(t *testing.T) { testLAFailureCounter(t, newStore) })
	t.Run("RecordPushRoundTripsStateAndInstant", func(t *testing.T) { testLARecordPush(t, newStore) })
	t.Run("DeleteByIDTreatsMissingAsSuccess", func(t *testing.T) { testLADeleteByIDMissing(t, newStore) })
	t.Run("ConcurrentFirstRegistrationRace", func(t *testing.T) { testLAConcurrentFirstRegistrationRace(t, newStore) })
	t.Run("DeleteByIDRemovesExistingRow", func(t *testing.T) { testLADeleteByIDRemovesExistingRow(t, newStore) })
	t.Run("DeleteByIDSkipsReRegisteredRow", func(t *testing.T) { testLADeleteByIDSkipsReRegisteredRow(t, newStore) })
	t.Run("RevisionMatchesAfterRegistrationChanges", func(t *testing.T) { testLARevisionMatches(t, newStore) })
	t.Run("StaleRevisionOutcomesLeaveRefreshedRowUntouched", func(t *testing.T) { testLAStaleRevisionOutcomes(t, newStore) })
	t.Run("UsageCountsForRegistrationCaps", func(t *testing.T) { testLAUsage(t, newStore) })
	t.Run("UsageIgnoresExpiredRows", func(t *testing.T) { testLAUsageIgnoresExpired(t, newStore) })
	t.Run("AdminSnapshotAndActiveList", func(t *testing.T) { testLAAdminSnapshot(t, newStore) })
	t.Run("AdminSnapshotFilters", func(t *testing.T) { testLAAdminSnapshotFilters(t, newStore) })
}

// testLAAdminSnapshot pins the admin read: Snapshot counts one region's
// unexpired rows (stale = never pushed or pushed before staleBefore;
// failing = a failure streak; sandbox by APNs environment), and ListActive
// pages the same rows newest created first.
func testLAAdminSnapshot(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	now := base.Add(time.Hour)
	add := func(token string, created time.Time, mutate func(*liveactivities.NewLiveActivity)) liveactivities.LiveActivity {
		t.Helper()
		in := fullLAIn(token, "act-"+token)
		in.ExpiresAt = now.Add(time.Hour)
		if mutate != nil {
			mutate(&in)
		}
		la, err := repo.Upsert(ctx, in, created)
		if err != nil {
			t.Fatalf("Upsert %s: %v", token, err)
		}
		return la
	}
	// never pushed and registered long ago, sandbox: stale.
	stale := add("stale", base, nil)
	// never pushed but registered a moment ago: its first push is not due
	// yet, so it is not stale (the age runs from registration).
	newcomer := add("newcomer", now.Add(-30*time.Second), nil)
	// pushed a minute ago, production, one failure: fresh but failing.
	failing := add("failing", base.Add(time.Minute), func(in *liveactivities.NewLiveActivity) { in.APNSSandbox = false })
	if _, err := repo.RecordPush(ctx, failing.ID, failing.Revision, liveactivities.EmptyContentState(), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.RecordFailure(ctx, failing.ID, failing.Revision); err != nil {
		t.Fatal(err)
	}
	// pushed long ago: stale.
	old := add("old", base.Add(2*time.Minute), nil)
	if _, err := repo.RecordPush(ctx, old.ID, old.Revision, liveactivities.EmptyContentState(), now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// expired, and another region's: never counted or listed.
	add("expired", base.Add(3*time.Minute), func(in *liveactivities.NewLiveActivity) { in.ExpiresAt = now })
	add("foreign", base.Add(4*time.Minute), func(in *liveactivities.NewLiveActivity) { in.RegionID = 2 })

	staleBefore := now.Add(-2 * time.Minute)
	want := liveactivities.Snapshot{Active: 4, Stale: 2, Failing: 1, Sandbox: 3}
	first, err := repo.SnapshotWithActive(ctx, 1, now, staleBefore, liveactivities.ActivePageRequest{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if first.Snapshot != want || first.Matching != 4 {
		t.Fatalf("first summary = %+v, matching = %d, want %+v and 4", first.Snapshot, first.Matching, want)
	}
	page := first.Activities
	if len(page) != 3 || page[0].ID != newcomer.ID || page[1].ID != old.ID || page[2].ID != failing.ID {
		t.Fatalf("first page = %+v, want [newcomer old failing]", page)
	}
	page = page[1:]
	if page[1].LastPushedAt == nil || page[1].ConsecutiveFailures != 1 || page[1].APNSSandbox {
		t.Errorf("failing row = %+v", page[1])
	}
	second, err := repo.SnapshotWithActive(ctx, 1, now, staleBefore, liveactivities.ActivePageRequest{Limit: 3, Offset: 3})
	if err != nil {
		t.Fatal(err)
	}
	if second.Snapshot != want || second.Matching != 4 || len(second.Activities) != 1 || second.Activities[0].ID != stale.ID {
		t.Fatalf("second page = %+v, want %+v and one stale row", second, want)
	}
	empty, err := repo.SnapshotWithActive(ctx, 3, now, staleBefore, liveactivities.ActivePageRequest{Limit: 10})
	if err != nil || empty.Snapshot != (liveactivities.Snapshot{}) || empty.Matching != 0 || len(empty.Activities) != 0 {
		t.Fatalf("SnapshotWithActive(3) = (%+v, %v); want zero", empty, err)
	}

	sandbox := false
	filtered, err := repo.SnapshotWithActive(ctx, 1, now, staleBefore, liveactivities.ActivePageRequest{
		Limit: 1, State: "failing", APNSSandbox: &sandbox,
	})
	if err != nil || filtered.Snapshot != want || filtered.Matching != 1 ||
		len(filtered.Activities) != 1 || filtered.Activities[0].ID != failing.ID {
		t.Errorf("filtered = (%+v, %v), want unchanged summary and one failing production activity", filtered, err)
	}
}

// testLAUsage pins the counts the registration caps read (SC-03).
func testLAUsage(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	add := func(token, activity, push, stop string, region int64) {
		t.Helper()
		in := fullLAIn(token, activity)
		in.PushToken, in.StopID, in.RegionID = push, stop, region
		if _, err := repo.Upsert(ctx, in, base); err != nil {
			t.Fatalf("Upsert %s: %v", token, err)
		}
	}
	add("t1", "a1", "p1", "s1", 1)
	add("t2", "a2", "p1", "s1", 1)
	add("t3", "a3", "p2", "s2", 1)
	add("t4", "a4", "p3", "s1", 2)

	u, err := repo.Usage(ctx, 1, "a2", "p1", "s1", base)
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	want := liveactivities.Usage{Total: 4, InRegion: 3, StopsInRegion: 2, ForPushToken: 2, OnStop: 2, Exists: true, ExistingStopID: "s1"}
	if u != want {
		t.Fatalf("Usage(existing) = %+v, want %+v", u, want)
	}
	u, err = repo.Usage(ctx, 2, "new", "p9", "s9", base)
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	want = liveactivities.Usage{Total: 4, InRegion: 1, StopsInRegion: 1, ForPushToken: 0, OnStop: 0}
	if u != want {
		t.Fatalf("Usage(new) = %+v, want %+v", u, want)
	}
}

func testLAUsageIgnoresExpired(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	now := base.Add(time.Hour)
	addWithExp := func(token, activity, push, stop string, region int64, exp time.Time) {
		t.Helper()
		in := fullLAIn(token, activity)
		in.PushToken, in.StopID, in.RegionID, in.ExpiresAt = push, stop, region, exp
		if _, err := repo.Upsert(ctx, in, base); err != nil {
			t.Fatalf("Upsert %s: %v", token, err)
		}
	}
	// Expired before now, expired at exact boundary (expires_at == now), and active (+1s).
	addWithExp("t-exp1", "exp-1", "p-exp", "s-exp", 1, now.Add(-time.Second))
	addWithExp("t-eq", "eq-1", "p-exp", "s-exp", 1, now)
	addWithExp("t-exp-r2", "exp-r2", "p-r2", "s-r2", 2, now.Add(-time.Minute))
	addWithExp("t-exp-shared", "exp-shared", "p-act", "s-act", 1, now.Add(-time.Second))
	addWithExp("t-act", "act-1", "p-act", "s-act", 1, now.Add(time.Second))

	u, err := repo.Usage(ctx, 1, "exp-1", "p-exp", "s-exp", now)
	if err != nil {
		t.Fatalf("Usage(expired): %v", err)
	}
	want := liveactivities.Usage{Total: 1, InRegion: 1, StopsInRegion: 1}
	if u != want {
		t.Fatalf("Usage(expired) = %+v, want %+v", u, want)
	}

	u, err = repo.Usage(ctx, 1, "eq-1", "p-act", "s-act", now)
	if err != nil {
		t.Fatalf("Usage(boundary): %v", err)
	}
	want = liveactivities.Usage{Total: 1, InRegion: 1, StopsInRegion: 1, ForPushToken: 1, OnStop: 1}
	if u != want {
		t.Fatalf("Usage(boundary) = %+v, want %+v", u, want)
	}

	u, err = repo.Usage(ctx, 1, "act-1", "p-act", "s-act", now)
	if err != nil {
		t.Fatalf("Usage(active): %v", err)
	}
	want = liveactivities.Usage{Total: 1, InRegion: 1, StopsInRegion: 1, ForPushToken: 1, OnStop: 1, Exists: true, ExistingStopID: "s-act"}
	if u != want {
		t.Fatalf("Usage(active) = %+v, want %+v", u, want)
	}

	// Once act-1 also passes expiry, Caps with limit 1 allow a new registration everywhere.
	later := now.Add(time.Second)
	u, err = repo.Usage(ctx, 1, "new", "p-act", "s-act", later)
	if err != nil {
		t.Fatalf("Usage(all expired): %v", err)
	}
	if u != (liveactivities.Usage{}) {
		t.Fatalf("Usage(all expired) = %+v, want zero", u)
	}
	caps := liveactivities.Caps{PerPushToken: 1, PerRegion: 1, StopsPerRegion: 1, Total: 1}
	if got := caps.Check(u, "s-act"); got != liveactivities.CapOK {
		t.Fatalf("Caps.Check(all expired) = %v, want CapOK", got)
	}
}

func fullLAIn(token, activityID string) liveactivities.NewLiveActivity {
	return liveactivities.NewLiveActivity{
		RegionID: 1, Token: token, ExpiresAt: base.Add(8 * time.Hour),
		ActivityID: activityID, PushToken: "push-" + activityID, APNSSandbox: true,
		StopID: "1_570", RouteShortName: "44", TripHeadsign: "Ballard",
		TripID: "1_604370", ServiceDate: 1754809200000, VehicleID: "1_4361", StopSequence: ptr(int64(0)),
	}
}

// findLAByToken reads back the "tok-a" row every subtest registers via List,
// proving the store round trip rather than trusting Upsert's return value.
func findLAByToken(t *testing.T, repo liveactivities.Repository) liveactivities.LiveActivity {
	const token = "tok-a"
	t.Helper()
	list, err := repo.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, la := range list {
		if la.Token == token {
			return la
		}
	}
	t.Fatalf("List() missing token %q (got %+v)", token, list)
	return liveactivities.LiveActivity{}
}

func testLAUpsertInserts(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	in := fullLAIn("tok-a", "act-a")
	created, err := repo.Upsert(ctx, in, base)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	got := findLAByToken(t, repo)
	if got.ID != created.ID || got.Token != "tok-a" || got.ActivityID != "act-a" || got.PushToken != "push-act-a" ||
		!got.APNSSandbox || got.StopID != "1_570" || got.RouteShortName != "44" || got.TripHeadsign != "Ballard" ||
		got.TripID != "1_604370" || got.ServiceDate != 1754809200000 || got.VehicleID != "1_4361" ||
		got.StopSequence == nil || *got.StopSequence != 0 {
		t.Errorf("round trip lost a field: %+v", got)
	}
	if !got.ExpiresAt.Equal(base.Add(8*time.Hour)) || !got.CreatedAt.Equal(base) {
		t.Errorf("ExpiresAt=%v CreatedAt=%v", got.ExpiresAt, got.CreatedAt)
	}
	if got.LastPushedAt != nil || got.ConsecutiveFailures != 0 || len(got.LastContentState.Arrivals) != 0 {
		t.Errorf("fresh row bookkeeping: %+v", got)
	}
}

func seedLAWithBookkeeping(t *testing.T, newStore newLiveActivityStoreFunc, token string) (liveactivities.Repository, liveactivities.LiveActivity) {
	t.Helper()
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	first, err := repo.Upsert(ctx, fullLAIn(token, "act-a"), base)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if _, _, failErr := repo.RecordFailure(ctx, first.ID, first.Revision); failErr != nil {
		t.Fatal(failErr)
	}
	state := liveactivities.ContentState{Arrivals: []liveactivities.ArrivalInfo{{DepartureTime: 1, ScheduleStatus: "on_time"}}}
	if _, pushErr := repo.RecordPush(ctx, first.ID, first.Revision, state, base.Add(time.Minute)); pushErr != nil {
		t.Fatal(pushErr)
	}
	rows, err := repo.List(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("List after seed: %v rows=%+v", err, rows)
	}
	return repo, rows[0]
}

func testLAUpsertUpdates(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, first := seedLAWithBookkeeping(t, newStore, "tok-a")
	ctx := context.Background()

	in := fullLAIn("tok-IGNORED", "act-a") // same activity, rotated token
	in.PushToken = "push-rotated"
	in.APNSSandbox = false
	in.StopSequence = nil
	in.ExpiresAt = base.Add(99 * time.Hour)
	second, err := repo.Upsert(ctx, in, base.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("Upsert update: %v", err)
	}
	if second.ID != first.ID || second.Token != "tok-a" {
		t.Errorf("update must keep id/token: first=%+v second=%+v", first, second)
	}
	got := findLAByToken(t, repo)
	if got.PushToken != "push-rotated" || got.APNSSandbox || got.StopSequence != nil {
		t.Errorf("registration fields not rewritten: %+v", got)
	}
	if !got.ExpiresAt.Equal(base.Add(8*time.Hour)) || got.ConsecutiveFailures != 1 ||
		got.LastPushedAt == nil || !got.LastPushedAt.Equal(base.Add(time.Minute)) ||
		len(got.LastContentState.Arrivals) != 1 {
		t.Errorf("update must preserve expiry and bookkeeping: %+v", got)
	}
	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("update must not insert a second row: %d rows", len(list))
	}
}

func testLAUpsertExpiredKeepsTokenAndExpiry(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, prev := seedLAWithBookkeeping(t, newStore, "tok-expired")
	ctx := context.Background()

	// Exercise both exact expiry (expires_at == now) and strictly past expiry.
	for i, skew := range []time.Duration{0, time.Minute} {
		now := prev.ExpiresAt.Add(skew)
		in := fullLAIn("tok-fresh", "act-a")
		in.PushToken = "push-fresh"
		in.ExpiresAt = now.Add(8 * time.Hour)
		got, upsertErr := repo.Upsert(ctx, in, now)
		if upsertErr != nil {
			t.Fatalf("step %d Upsert: %v", i, upsertErr)
		}
		// Hard expiry (spec §2.1/6.1): expired row must not be replaced or extended.
		if got.ID != prev.ID || got.Token != prev.Token || !got.ExpiresAt.Equal(prev.ExpiresAt) ||
			got.Revision != prev.Revision || got.ConsecutiveFailures != prev.ConsecutiveFailures ||
			got.PushToken != prev.PushToken {
			t.Fatalf("step %d re-register = %+v, want unchanged expired row %+v", i, got, prev)
		}
		if got.LastPushedAt == nil || !got.LastPushedAt.Equal(*prev.LastPushedAt) || len(got.LastContentState.Arrivals) != 1 {
			t.Fatalf("step %d bookkeeping = %+v, want preserved %+v", i, got, prev)
		}
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != prev.ID {
		t.Fatalf("List = %+v, want single row id=%d", list, prev.ID)
	}
}

func testLAUpsertRegionScoped(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	if _, err := repo.Upsert(ctx, fullLAIn("tok-1", "act-a"), base); err != nil {
		t.Fatal(err)
	}
	in := fullLAIn("tok-2", "act-a")
	in.RegionID = 2
	if _, err := repo.Upsert(ctx, in, base); err != nil {
		t.Fatalf("same activity id in another region must insert: %v", err)
	}
	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Errorf("want 2 rows, got %d", len(list))
	}
}

func testLADeleteByToken(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	if _, err := repo.Upsert(ctx, fullLAIn("tok-a", "act-a"), base); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(ctx, 2, "tok-a"); !errors.Is(err, liveactivities.ErrNotFound) {
		t.Errorf("wrong region: err = %v, want ErrNotFound", err)
	}
	if err := repo.Delete(ctx, 1, "tok-a"); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if err := repo.Delete(ctx, 1, "tok-a"); !errors.Is(err, liveactivities.ErrNotFound) {
		t.Errorf("second delete: err = %v, want ErrNotFound", err)
	}
}

func testLADeleteByPushToken(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	a := fullLAIn("tok-a", "act-a")
	b := fullLAIn("tok-b", "act-b")
	b.PushToken = a.PushToken
	c := fullLAIn("tok-c", "act-c")
	for _, in := range []liveactivities.NewLiveActivity{a, b, c} {
		if _, err := repo.Upsert(ctx, in, base); err != nil {
			t.Fatal(err)
		}
	}
	n, err := repo.DeleteByPushToken(ctx, a.PushToken)
	if err != nil || n != 2 {
		t.Errorf("DeleteByPushToken = %d, %v; want 2, nil", n, err)
	}
	n, err = repo.DeleteByPushToken(ctx, "nope")
	if err != nil || n != 0 {
		t.Errorf("unknown token = %d, %v; want 0, nil", n, err)
	}
	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Token != "tok-c" {
		t.Errorf("survivor: %+v", list)
	}
}

func testLAFailureCounter(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	la, err := repo.Upsert(ctx, fullLAIn("tok-a", "act-a"), base)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	for want := int64(1); want <= 3; want++ {
		got, recorded, recErr := repo.RecordFailure(ctx, la.ID, la.Revision)
		if recErr != nil || !recorded || got != want {
			t.Fatalf("RecordFailure #%d = (%d, %v, %v)", want, got, recorded, recErr)
		}
	}
	if resetErr := repo.ResetFailures(ctx, la.ID, la.Revision); resetErr != nil {
		t.Fatal(resetErr)
	}
	if got := findLAByToken(t, repo); got.ConsecutiveFailures != 0 {
		t.Errorf("after reset: %d", got.ConsecutiveFailures)
	}
	if _, recorded, missErr := repo.RecordFailure(ctx, 999999, 0); !errors.Is(missErr, liveactivities.ErrNotFound) || recorded {
		t.Errorf("missing row: recorded=%v err = %v, want false, ErrNotFound", recorded, missErr)
	}
}

func testLARecordPush(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	la, err := repo.Upsert(ctx, fullLAIn("tok-a", "act-a"), base)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	state := liveactivities.ContentState{Arrivals: []liveactivities.ArrivalInfo{
		{DepartureTime: 1767980460, ScheduleStatus: "on_time", ScheduleDeviation: 60, IsArrival: false},
		{DepartureTime: 1767981000, ScheduleStatus: "delayed", ScheduleDeviation: 240, IsArrival: true},
	}}
	at := base.Add(90 * time.Second)
	if pushed, pushErr := repo.RecordPush(ctx, la.ID, la.Revision, state, at); pushErr != nil || !pushed {
		t.Fatalf("RecordPush = (%v, %v), want (true, nil)", pushed, pushErr)
	}
	got := findLAByToken(t, repo)
	if got.LastPushedAt == nil || !got.LastPushedAt.Equal(at) {
		t.Errorf("LastPushedAt = %v, want %v", got.LastPushedAt, at)
	}
	if liveactivities.Changed(got.LastContentState, state) {
		t.Errorf("state round trip: got %+v want %+v", got.LastContentState, state)
	}
}

func testLADeleteByIDMissing(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, _ := newStore(t)
	if deleted, err := repo.DeleteByID(context.Background(), 424242, 0); err != nil || deleted {
		t.Errorf("DeleteByID(missing) = %v, %v; want false, nil", deleted, err)
	}
}

// countLAByActivity counts the rows in list whose ActivityID matches
// activityID -- the concurrent-race subtest needs to see exactly one
// survivor for the activity every goroutine raced to register.
func countLAByActivity(list []liveactivities.LiveActivity, activityID string) int {
	n := 0
	for _, la := range list {
		if la.ActivityID == activityID {
			n++
		}
	}
	return n
}

// testLAConcurrentFirstRegistrationRace models
// testGhostBusConcurrentDuplicate (ghostbustest.go): several goroutines race
// Upsert on the same brand-new (region, activity_id) pair, each with a
// distinct token/push token standing in for distinct ActivityKit
// registrations of the same activity. Exactly the constraint-violation loser
// side of the race must surface as ErrDuplicate -- never a bare error -- and
// the winner's insert must leave exactly one row behind, matching Upsert's
// documented single-retry contract (design spec §2.1). A follow-up
// sequential Upsert against the same activity id must then hit the update
// path and succeed, proving the row the race left behind is usable, not
// wedged.
func testLAConcurrentFirstRegistrationRace(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		in := fullLAIn(fmt.Sprintf("tok-race-%d", i), "act-race")
		in.PushToken = fmt.Sprintf("push-race-%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := repo.Upsert(ctx, in, base)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	var okCount int
	for err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, liveactivities.ErrDuplicate):
			// expected loser outcome
		default:
			t.Fatalf("racing Upsert err = %v, want nil or ErrDuplicate", err)
		}
	}
	if okCount < 1 {
		t.Fatalf("race outcome ok=%d, want at least one winner", okCount)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := countLAByActivity(list, "act-race"); got != 1 {
		t.Fatalf("List() has %d rows for act-race, want 1", got)
	}

	// The row the race left behind must still take a normal update: this
	// Upsert must hit UpdateLiveActivityRegistration (the row already
	// exists), not mint a second row.
	if _, followupErr := repo.Upsert(ctx, fullLAIn("tok-race-followup", "act-race"), base); followupErr != nil {
		t.Fatalf("follow-up Upsert (update path) = %v, want nil", followupErr)
	}
	list, err = repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := countLAByActivity(list, "act-race"); got != 1 {
		t.Fatalf("List() after follow-up has %d rows for act-race, want 1", got)
	}
}

// testLADeleteByIDRemovesExistingRow asserts DeleteByID actually removes a
// known row (not just reporting success for a row that was never there,
// which is all testLADeleteByIDMissing exercises), and that deleting the
// same id a second time still reports no error.
func testLADeleteByIDRemovesExistingRow(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	created, err := repo.Upsert(ctx, fullLAIn("tok-delete-by-id", "act-delete-by-id"), base)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	if deleted, deleteErr := repo.DeleteByID(ctx, created.ID, created.Revision); deleteErr != nil || !deleted {
		t.Fatalf("DeleteByID(known) = %v, %v; want true, nil", deleted, deleteErr)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, la := range list {
		if la.ID == created.ID {
			t.Fatalf("List() after DeleteByID still contains id %d: %+v", created.ID, list)
		}
	}

	if deleted, secondErr := repo.DeleteByID(ctx, created.ID, created.Revision); secondErr != nil || deleted {
		t.Errorf("DeleteByID(already gone) = %v, %v; want false, nil", deleted, secondErr)
	}
}

// testLADeleteByIDSkipsReRegisteredRow pins the compare-and-delete contract:
// a re-registration bumps Revision, so a delete carrying the pre-rotation
// revision is a no-op and the refreshed row survives; the current revision
// deletes it.
func testLADeleteByIDSkipsReRegisteredRow(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	first, err := repo.Upsert(ctx, fullLAIn("tok-a", "act-a"), base)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	rotated := fullLAIn("tok-IGNORED", "act-a")
	rotated.PushToken = "push-rotated"
	second, err := repo.Upsert(ctx, rotated, base.Add(time.Minute))
	if err != nil {
		t.Fatalf("Upsert (rotation): %v", err)
	}
	if second.Revision != first.Revision+1 {
		t.Fatalf("Revision after rotation = %d, want %d", second.Revision, first.Revision+1)
	}
	if deleted, err := repo.DeleteByID(ctx, first.ID, first.Revision); err != nil || deleted {
		t.Errorf("DeleteByID(stale revision) = %v, %v; want false, nil", deleted, err)
	}
	if got := findLAByToken(t, repo); got.PushToken != "push-rotated" {
		t.Errorf("stale delete removed the refreshed row: %+v", got)
	}
	if deleted, err := repo.DeleteByID(ctx, first.ID, second.Revision); err != nil || !deleted {
		t.Errorf("DeleteByID(current revision) = %v, %v; want true, nil", deleted, err)
	}
}

// testLAStaleRevisionOutcomes pins the revision guards: outcome writes
// (RecordFailure, ResetFailures, RecordPush) carrying an older revision do
// nothing to a re-registered row, existing bookkeeping preserved on refresh
// stays intact, and matching-revision writes still succeed.
func testLAStaleRevisionOutcomes(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	rev0, err := repo.Upsert(ctx, fullLAIn("tok-a", "act-a"), base)
	if err != nil {
		t.Fatalf("Upsert initial: %v", err)
	}
	if _, _, failErr := repo.RecordFailure(ctx, rev0.ID, rev0.Revision); failErr != nil {
		t.Fatalf("seed failure: %v", failErr)
	}
	seedState := liveactivities.ContentState{Arrivals: []liveactivities.ArrivalInfo{{DepartureTime: 100, ScheduleStatus: "on_time"}}}
	seedTime := base.Add(time.Minute)
	if pushed, pushErr := repo.RecordPush(ctx, rev0.ID, rev0.Revision, seedState, seedTime); pushErr != nil || !pushed {
		t.Fatalf("seed push = (%v, %v), want (true, nil)", pushed, pushErr)
	}

	// Re-register with a new push token and stop: Revision bumps to 1 while
	// existing failure streak and push bookkeeping are preserved.
	refresh := fullLAIn("tok-ignored", "act-a")
	refresh.PushToken = "push-new-stop"
	refresh.StopID = "1_999"
	rev1, err := repo.Upsert(ctx, refresh, base.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("Upsert refresh: %v", err)
	}
	if rev1.Revision != rev0.Revision+1 || rev1.ConsecutiveFailures != 1 || rev1.LastPushedAt == nil || !rev1.LastPushedAt.Equal(seedTime) {
		t.Fatalf("refresh did not bump revision or preserve history: %+v", rev1)
	}

	// Stale RecordFailure / ResetFailures / RecordPush against rev0 must be no-ops.
	if streak, recorded, failErr := repo.RecordFailure(ctx, rev0.ID, rev0.Revision); failErr != nil || recorded || streak != 0 {
		t.Errorf("stale RecordFailure = (%d, %v, %v), want (0, false, nil)", streak, recorded, failErr)
	}
	if resetErr := repo.ResetFailures(ctx, rev0.ID, rev0.Revision); resetErr != nil {
		t.Errorf("stale ResetFailures = %v, want nil", resetErr)
	}
	staleState := liveactivities.ContentState{Arrivals: []liveactivities.ArrivalInfo{{DepartureTime: 999, ScheduleStatus: "delayed"}}}
	if pushed, pushErr := repo.RecordPush(ctx, rev0.ID, rev0.Revision, staleState, base.Add(5*time.Minute)); pushErr != nil || pushed {
		t.Errorf("stale RecordPush = (%v, %v), want (false, nil)", pushed, pushErr)
	}

	afterStale := findLAByToken(t, repo)
	if afterStale.ConsecutiveFailures != 1 || !afterStale.LastPushedAt.Equal(seedTime) || liveactivities.Changed(afterStale.LastContentState, seedState) {
		t.Fatalf("stale outcome mutated rev1: %+v", afterStale)
	}

	// Matching-revision calls against rev1 must still apply.
	newState := liveactivities.ContentState{Arrivals: []liveactivities.ArrivalInfo{{DepartureTime: 200, ScheduleStatus: "early"}}}
	newTime := base.Add(3 * time.Minute)
	if resetErr := repo.ResetFailures(ctx, rev1.ID, rev1.Revision); resetErr != nil {
		t.Fatalf("ResetFailures(rev1): %v", resetErr)
	}
	if pushed, pushErr := repo.RecordPush(ctx, rev1.ID, rev1.Revision, newState, newTime); pushErr != nil || !pushed {
		t.Fatalf("RecordPush(rev1) = (%v, %v), want (true, nil)", pushed, pushErr)
	}
	if streak, recorded, failErr := repo.RecordFailure(ctx, rev1.ID, rev1.Revision); failErr != nil || !recorded || streak != 1 {
		t.Fatalf("RecordFailure(rev1) = (%d, %v, %v), want (1, true, nil)", streak, recorded, failErr)
	}
}

func testLARevisionMatches(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := t.Context()
	putStoretestRegion(t, regionRepo, 1)
	in := fullLAIn("subscription", "activity")
	before, err := repo.Upsert(ctx, in, base)
	if err != nil {
		t.Fatal(err)
	}
	check := func(revision int64, want bool) {
		t.Helper()
		got, matchErr := repo.RevisionMatches(ctx, before.ID, revision)
		if matchErr != nil || got != want {
			t.Fatalf("RevisionMatches for revision %d: got (%v, %v), want (%v, nil)", revision, got, matchErr, want)
		}
	}
	check(before.Revision, true)
	in.StopID = "new-stop"
	after, err := repo.Upsert(ctx, in, base.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	check(before.Revision, false)
	check(after.Revision, true)
	if err := repo.Delete(ctx, after.RegionID, after.Token); err != nil {
		t.Fatal(err)
	}
	check(after.Revision, false)
}
