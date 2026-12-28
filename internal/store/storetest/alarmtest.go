package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// newAlarmStoreFunc is shorthand for the callback every alarm subtest
// receives: a fresh, migrated pair of repositories backed by the same
// underlying store.
type newAlarmStoreFunc func(*testing.T) (alarms.Repository, regions.Repository)

// RunAlarmRepository exercises an alarms.Repository/regions.Repository pair
// against the behavioral contract both engines must satisfy. Each subtest
// gets a fresh store from newStore.
func RunAlarmRepository(t *testing.T, newStore newAlarmStoreFunc) {
	t.Helper()

	t.Run("CreateGetRoundTrip", func(t *testing.T) { testAlarmCreateGetRoundTrip(t, newStore) })
	t.Run("StopSequenceZeroDistinctFromAbsent", func(t *testing.T) { testStopSequenceZeroDistinctFromAbsent(t, newStore) })
	t.Run("V1FindMatchesExactKey", func(t *testing.T) { testV1FindMatchesExactKey(t, newStore) })
	t.Run("V1DuplicateInsertReturnsErrDuplicate", func(t *testing.T) { testV1DuplicateInsertReturnsErrDuplicate(t, newStore) })
	t.Run("V2NeverDeduplicates", func(t *testing.T) { testV2NeverDeduplicates(t, newStore) })
	t.Run("CreateDeviceLimit", func(t *testing.T) { testCreateDeviceLimit(t, newStore) })
	t.Run("CreateDeviceLimitConcurrent", func(t *testing.T) { testCreateDeviceLimitConcurrent(t, newStore) })
	t.Run("CreateNonPositiveLimitMeansNoCap", func(t *testing.T) { testCreateNonPositiveDeviceLimit(t, newStore) })
	t.Run("DeleteByTokenReports204Contract", func(t *testing.T) { testDeleteByTokenReports204Contract(t, newStore) })
	t.Run("FailureCounterIncrementsAndResets", func(t *testing.T) { testFailureCounterIncrementsAndResets(t, newStore) })
	t.Run("ServiceDateBeyond32Bit", func(t *testing.T) { testServiceDateBeyond32Bit(t, newStore) })
	t.Run("RegionCascade", func(t *testing.T) { testAlarmRegionCascade(t, newStore) })
	t.Run("DeleteByIDTreatsMissingAsSuccess", func(t *testing.T) { testDeleteByIDTreatsMissingAsSuccess(t, newStore) })
	t.Run("RegionScopedReads", func(t *testing.T) { testAlarmRegionScopedReads(t, newStore) })
	t.Run("QueueSummary", func(t *testing.T) { testAlarmQueueSummary(t, newStore) })
	t.Run("DeferHidesAlarmFromListDueUntilItsInstant", func(t *testing.T) { testDeferHidesAlarmFromListDue(t, newStore) })
	t.Run("ListDueIsBoundedAndOrdered", func(t *testing.T) { testListDueIsBoundedAndOrdered(t, newStore) })
	t.Run("CountByUserPushID", func(t *testing.T) { testAlarmCountByUserPushID(t, newStore) })
	t.Run("ListByRegionPage", func(t *testing.T) { testAlarmListByRegionPage(t, newStore) })
	t.Run("CountAndOffsetPageByRegion", func(t *testing.T) { testAlarmOffsetPage(t, newStore) })
}

// testAlarmOffsetPage pins the admin list's offset paging and total: oldest
// first by id by default, newest created first on request, region-scoped.
func testAlarmOffsetPage(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	var ids []int64
	for i, tok := range []string{"o-a", "o-b", "o-c"} {
		a, err := repo.Create(ctx, fullAlarmIn(tok, 2), 0, base.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	other := fullAlarmIn("o-other", 2)
	other.RegionID = 2
	if _, err := repo.Create(ctx, other, 0, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		limit, offset int
		newest        bool
		want          []int64
	}{
		{2, 0, false, ids[:2]},
		{2, 2, false, ids[2:]},
		{2, 3, false, nil},
		{2, 0, true, []int64{ids[2], ids[1]}},
		{2, 1, true, []int64{ids[1], ids[0]}},
	} {
		page, total, err := repo.ListByRegionOffsetWithCount(ctx, 1, tc.limit, tc.offset, tc.newest, alarms.QueueFilter{})
		if err != nil {
			t.Fatalf("ListByRegionOffsetWithCount(%+v): %v", tc, err)
		}
		if total != 3 {
			t.Fatalf("ListByRegionOffsetWithCount(1, %+v) total = %d, want 3", tc, total)
		}
		var got []int64
		for _, a := range page {
			got = append(got, a.ID)
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("ListByRegionOffsetWithCount(limit %d, offset %d, newest %v) = %v, want %v", tc.limit, tc.offset, tc.newest, got, tc.want)
		}
	}
	empty, total, err := repo.ListByRegionOffsetWithCount(ctx, 3, 10, 0, false, alarms.QueueFilter{})
	if err != nil || total != 0 || len(empty) != 0 {
		t.Fatalf("ListByRegionOffsetWithCount(3) = (%+v, %d, %v); want empty, 0", empty, total, err)
	}
}

// testAlarmListByRegionPage pins the admin list's bounded read (SC-21).
func testAlarmListByRegionPage(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	var ids []int64
	for _, tok := range []string{"p-a", "p-b", "p-c"} {
		a, err := repo.Create(ctx, fullAlarmIn(tok, 2), 0, base)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	other := fullAlarmIn("p-other", 2)
	other.RegionID = 2
	if _, err := repo.Create(ctx, other, 0, base); err != nil {
		t.Fatal(err)
	}
	page, total, err := repo.ListByRegionPageWithCount(ctx, 1, 0, 2, alarms.QueueFilter{})
	if err != nil || total != 3 || len(page) != 2 || page[0].ID != ids[0] || page[1].ID != ids[1] {
		t.Fatalf("first page = (%+v, %d, %v)", page, total, err)
	}
	page, total, err = repo.ListByRegionPageWithCount(ctx, 1, ids[1], 2, alarms.QueueFilter{})
	if err != nil || total != 3 || len(page) != 1 || page[0].ID != ids[2] {
		t.Fatalf("second page = (%+v, %d, %v)", page, total, err)
	}
	empty, emptyTotal, err := repo.ListByRegionPageWithCount(ctx, 3, 0, 10, alarms.QueueFilter{})
	if err != nil || emptyTotal != 0 || len(empty) != 0 {
		t.Fatalf("ListByRegionPageWithCount(3) = (%+v, %d, %v); want empty, 0", empty, emptyTotal, err)
	}
}

// testListDueIsBoundedAndOrdered pins the sweep's batch contract (SC-01):
// at most limit rows, the longest-due first (check_after, then id), so a
// flood of fresh alarms cannot make one sweep unbounded.
func testListDueIsBoundedAndOrdered(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	var ids []int64
	for _, tok := range []string{"tok-a", "tok-b", "tok-c", "tok-d"} {
		a, err := repo.Create(ctx, fullAlarmIn(tok, 2), 0, base)
		if err != nil {
			t.Fatalf("Create(%s): %v", tok, err)
		}
		ids = append(ids, a.ID)
	}
	// tok-a was deferred and has since come due: its check_after is a real
	// past instant, which sorts after the fresh rows' 0.
	if err := repo.Defer(ctx, ids[0], base.Add(time.Minute)); err != nil {
		t.Fatalf("Defer: %v", err)
	}
	got, err := repo.ListDue(ctx, base.Add(time.Hour), 2)
	if err != nil {
		t.Fatalf("ListDue: %v", err)
	}
	if len(got) != 2 || got[0].ID != ids[1] || got[1].ID != ids[2] {
		gotIDs := make([]int64, len(got))
		for i, a := range got {
			gotIDs[i] = a.ID
		}
		t.Fatalf("ListDue(limit 2) ids = %v, want [%d %d]", gotIDs, ids[1], ids[2])
	}
	all, err := repo.ListDue(ctx, base.Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("ListDue: %v", err)
	}
	if len(all) != 4 || all[3].ID != ids[0] {
		t.Fatalf("ListDue(limit 10) = %d rows, last id %v; want 4 rows ending with the deferred one", len(all), all)
	}
}

// testAlarmCountByUserPushID backs the per-device live-alarm cap (SC-01):
// it counts across every region and API version, and only that token.
func testAlarmCountByUserPushID(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	in := fullAlarmIn("tok-1", 2)
	if _, err := repo.Create(ctx, in, 0, base); err != nil {
		t.Fatal(err)
	}
	in = fullAlarmIn("tok-2", 1)
	in.RegionID = 2
	if _, err := repo.Create(ctx, in, 0, base); err != nil {
		t.Fatal(err)
	}
	in = fullAlarmIn("tok-3", 2)
	in.UserPushID = "someone-else"
	if _, err := repo.Create(ctx, in, 0, base); err != nil {
		t.Fatal(err)
	}
	if n, err := repo.CountByUserPushID(ctx, "push-1"); err != nil || n != 2 {
		t.Fatalf("CountByUserPushID(push-1) = %d, %v; want 2", n, err)
	}
	if n, err := repo.CountByUserPushID(ctx, "nobody"); err != nil || n != 0 {
		t.Fatalf("CountByUserPushID(nobody) = %d, %v; want 0", n, err)
	}
}

func testCreateDeviceLimitConcurrent(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	const limit = 1
	start := make(chan struct{})
	errs := make(chan error, 2)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start

			in := fullAlarmIn(fmt.Sprintf("concurrent-%d", i), 2)
			_, err := repo.Create(ctx, in, limit, base)
			errs <- err
		}(i)
	}

	close(start)
	wg.Wait()
	close(errs)

	var created, rejected int
	for err := range errs {
		switch {
		case err == nil:
			created++
		case errors.Is(err, alarms.ErrDeviceLimit):
			rejected++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if created != 1 || rejected != 1 {
		t.Fatalf("created = %d, rejected = %d; want 1 each", created, rejected)
	}
}

// testCreateDeviceLimit verifies that the device limit is enforced
// atomically and that V1 idempotency takes precedence over the limit.
func testCreateDeviceLimit(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	const limit = 2

	// First alarm.
	first := fullAlarmIn("tok-1", 2)
	if _, err := repo.Create(ctx, first, limit, base); err != nil {
		t.Fatalf("Create(first): %v", err)
	}

	// Second alarm for the same device reaches the limit.
	second := fullAlarmIn("tok-2", 2)
	if _, err := repo.Create(ctx, second, limit, base); err != nil {
		t.Fatalf("Create(second): %v", err)
	}

	// Third alarm must be rejected.
	third := fullAlarmIn("tok-3", 2)
	if _, err := repo.Create(ctx, third, limit, base); !errors.Is(err, alarms.ErrDeviceLimit) {
		t.Fatalf("Create(at limit) = %v, want ErrDeviceLimit", err)
	}

	// V1 duplicate detection must happen before the device-limit check.
	v1 := fullAlarmIn("tok-v1", 1)
	v1.UserPushID = "push-v1"
	if _, err := repo.Create(ctx, v1, limit, base); err != nil {
		t.Fatalf("Create(V1 first): %v", err)
	}

	v1Duplicate := fullAlarmIn("tok-v1-duplicate", 1)
	v1Duplicate.UserPushID = "push-v1"
	if _, err := repo.Create(ctx, v1Duplicate, 1, base); !errors.Is(err, alarms.ErrDuplicate) {
		t.Fatalf("Create(V1 duplicate at limit) = %v, want ErrDuplicate", err)
	}
}

// testCreateNonPositiveDeviceLimit verifies that limit <= 0 disables the
// per-device cap while keeping V1 duplicate rejection active.
func testCreateNonPositiveDeviceLimit(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	for i, limit := range []int64{0, -1, 0} {
		if _, err := repo.Create(ctx, fullAlarmIn(fmt.Sprintf("uncapped-%d", i), 2), limit, base); err != nil {
			t.Fatalf("Create(limit=%d): %v", limit, err)
		}
	}
	if _, err := repo.Create(ctx, fullAlarmIn("uncapped-v1-a", 1), -1, base); err != nil {
		t.Fatalf("Create(V1 limit=-1): %v", err)
	}
	if _, err := repo.Create(ctx, fullAlarmIn("uncapped-v1-b", 1), -1, base); !errors.Is(err, alarms.ErrDuplicate) {
		t.Fatalf("Create(V1 dup limit=-1) = %v, want ErrDuplicate", err)
	}
}

// seedAlarmRegions upserts the two regions testAlarmRegionScopedReads uses.
// Region 0 is deliberately one of them: it is a real region (Tampa Bay), so
// a repository that treats 0 as "no region" fails here.
func seedAlarmRegions(t *testing.T, repo regions.Repository) {
	t.Helper()
	err := repo.UpsertFromDirectory(context.Background(), []regions.Region{
		{ID: 0, Name: "Tampa Bay", OBABaseURL: "https://tampa.example/", Language: "en", Active: true},
		{ID: 1, Name: "Puget Sound", OBABaseURL: "https://puget.example/", Language: "en", Active: true},
	}, base)
	if err != nil {
		t.Fatalf("seed regions: %v", err)
	}
}

// fullAlarmIn builds a NewAlarm with every field set, for the subtests that
// need a fully-populated starting row. RegionID is always 1: subtests that
// need a different region call putStoretestRegion for the extra id and set
// RegionID on the returned value themselves. StopSequence defaults to
// ptr(0): the zero value is a real stop sequence (the trip's first stop)
// and must be distinguishable from an absent one throughout the suite
// unless a subtest overrides it.
func fullAlarmIn(token string, apiVersion int) alarms.NewAlarm {
	return alarms.NewAlarm{
		RegionID:        1,
		Token:           token,
		APIVersion:      apiVersion,
		UserPushID:      "push-1",
		OperatingSystem: "ios",
		APNSSandbox:     true,
		StopID:          "stop-1",
		TripID:          "trip-1",
		ServiceDate:     1755657600123,
		VehicleID:       "vehicle-1",
		StopSequence:    ptr(int64(0)),
		SecondsBefore:   600,
		Message:         "The 44 to Ballard leaves in 10 minutes",
	}
}

// findAlarmByToken locates an alarm by token in a List() result, failing the
// test if it is not present.
func findAlarmByToken(t *testing.T, list []alarms.Alarm, token string) alarms.Alarm {
	t.Helper()
	for _, a := range list {
		if a.Token == token {
			return a
		}
	}
	t.Fatalf("List() missing alarm with token %q (got %+v)", token, list)
	return alarms.Alarm{}
}

// testAlarmCreateGetRoundTrip asserts that Create with every field set
// stores and returns every field, that List surfaces the same row (V2
// alarms have no dedicated Get, so List is how they are read back), and that
// a fresh alarm starts with FailureCount 0.
func testAlarmCreateGetRoundTrip(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	in := fullAlarmIn("tok-round-trip", 2)
	created, err := repo.Create(ctx, in, 0, base)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Token != in.Token {
		t.Errorf("Create() Token = %q, want %q (token echoed)", created.Token, in.Token)
	}
	if created.FailureCount != 0 {
		t.Errorf("Create() FailureCount = %d, want 0", created.FailureCount)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := findAlarmByToken(t, list, "tok-round-trip")

	if got.RegionID != in.RegionID {
		t.Errorf("RegionID = %d, want %d", got.RegionID, in.RegionID)
	}
	if got.APIVersion != in.APIVersion {
		t.Errorf("APIVersion = %d, want %d", got.APIVersion, in.APIVersion)
	}
	if got.UserPushID != in.UserPushID {
		t.Errorf("UserPushID = %q, want %q", got.UserPushID, in.UserPushID)
	}
	if got.OperatingSystem != in.OperatingSystem {
		t.Errorf("OperatingSystem = %q, want %q", got.OperatingSystem, in.OperatingSystem)
	}
	if got.APNSSandbox != in.APNSSandbox {
		t.Errorf("APNSSandbox = %v, want %v", got.APNSSandbox, in.APNSSandbox)
	}
	if got.StopID != in.StopID {
		t.Errorf("StopID = %q, want %q", got.StopID, in.StopID)
	}
	if got.TripID != in.TripID {
		t.Errorf("TripID = %q, want %q", got.TripID, in.TripID)
	}
	if got.ServiceDate != in.ServiceDate {
		t.Errorf("ServiceDate = %d, want %d", got.ServiceDate, in.ServiceDate)
	}
	if got.VehicleID != in.VehicleID {
		t.Errorf("VehicleID = %q, want %q", got.VehicleID, in.VehicleID)
	}
	if got.StopSequence == nil || *got.StopSequence != *in.StopSequence {
		t.Errorf("StopSequence = %v, want %v", got.StopSequence, in.StopSequence)
	}
	if got.SecondsBefore != in.SecondsBefore {
		t.Errorf("SecondsBefore = %d, want %d", got.SecondsBefore, in.SecondsBefore)
	}
	if got.Message != in.Message {
		t.Errorf("Message = %q, want %q", got.Message, in.Message)
	}
	if got.FailureCount != 0 {
		t.Errorf("FailureCount = %d, want 0", got.FailureCount)
	}
	if !got.CreatedAt.Equal(base) {
		t.Errorf("CreatedAt = %v, want %v", got.CreatedAt, base)
	}
}

// testStopSequenceZeroDistinctFromAbsent asserts that StopSequence: ptr(0)
// and StopSequence: nil round-trip as distinguishable values -- 0 is a real
// stop sequence (the trip's first stop), not a signal that the field was
// omitted.
func testStopSequenceZeroDistinctFromAbsent(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	zeroIn := fullAlarmIn("tok-zero", 2)
	zeroIn.StopSequence = ptr(int64(0))
	if _, err := repo.Create(ctx, zeroIn, 0, base); err != nil {
		t.Fatalf("Create(zero): %v", err)
	}

	absentIn := fullAlarmIn("tok-absent", 2)
	absentIn.StopSequence = nil
	if _, err := repo.Create(ctx, absentIn, 0, base); err != nil {
		t.Fatalf("Create(absent): %v", err)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	zeroGot := findAlarmByToken(t, list, "tok-zero")
	absentGot := findAlarmByToken(t, list, "tok-absent")

	if zeroGot.StopSequence == nil {
		t.Fatal("tok-zero StopSequence = nil, want *0 (a real stop sequence, not absent)")
	}
	if *zeroGot.StopSequence != 0 {
		t.Errorf("tok-zero StopSequence = %d, want 0", *zeroGot.StopSequence)
	}
	if absentGot.StopSequence != nil {
		t.Errorf("tok-absent StopSequence = %v, want nil", *absentGot.StopSequence)
	}
}

// testV1FindMatchesExactKey asserts that FindV1 hits only when every one of
// the five key fields (region, user push id, trip id, stop id, service date)
// matches, and returns alarms.ErrNotFound when any single field differs.
func testV1FindMatchesExactKey(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)

	in := fullAlarmIn("tok-v1-key", 1)
	created, err := repo.Create(ctx, in, 0, base)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	key := alarms.V1Key{
		RegionID:    in.RegionID,
		UserPushID:  in.UserPushID,
		TripID:      in.TripID,
		StopID:      in.StopID,
		ServiceDate: in.ServiceDate,
	}
	got, err := repo.FindV1(ctx, key)
	if err != nil {
		t.Fatalf("FindV1(exact key): %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("FindV1(exact key) ID = %d, want %d", got.ID, created.ID)
	}

	variants := []struct {
		name string
		key  alarms.V1Key
	}{
		{"RegionID", func() alarms.V1Key { k := key; k.RegionID = 2; return k }()},
		{"UserPushID", func() alarms.V1Key { k := key; k.UserPushID = "other-push"; return k }()},
		{"TripID", func() alarms.V1Key { k := key; k.TripID = "other-trip"; return k }()},
		{"StopID", func() alarms.V1Key { k := key; k.StopID = "other-stop"; return k }()},
		{"ServiceDate", func() alarms.V1Key { k := key; k.ServiceDate = key.ServiceDate + 1; return k }()},
	}
	for _, v := range variants {
		if _, err := repo.FindV1(ctx, v.key); !errors.Is(err, alarms.ErrNotFound) {
			t.Errorf("FindV1(%s changed) = %v, want alarms.ErrNotFound", v.name, err)
		}
	}
}

// testV1DuplicateInsertReturnsErrDuplicate asserts that a second V1 Create
// sharing the same idempotency key (region, user push id, trip id, stop id,
// service date) as an existing V1 alarm loses the dedupe race and returns
// alarms.ErrDuplicate, rather than minting a second alarm that fires twice.
func testV1DuplicateInsertReturnsErrDuplicate(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	first := fullAlarmIn("tok-v1-first", 1)
	if _, err := repo.Create(ctx, first, 0, base); err != nil {
		t.Fatalf("Create(first): %v", err)
	}

	second := fullAlarmIn("tok-v1-second", 1) // different token, identical V1 key
	if _, err := repo.Create(ctx, second, 0, base); !errors.Is(err, alarms.ErrDuplicate) {
		t.Fatalf("Create(duplicate V1 key) = %v, want alarms.ErrDuplicate", err)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("List() = %d alarms, want 1 (the duplicate must not have been inserted)", len(list))
	}
}

// testV2NeverDeduplicates asserts that two V2 Creates sharing what would be
// a V1 dedupe key both succeed and leave two independent rows: the partial
// unique index only applies WHERE api_version = 1.
func testV2NeverDeduplicates(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	first := fullAlarmIn("tok-v2-first", 2)
	if _, err := repo.Create(ctx, first, 0, base); err != nil {
		t.Fatalf("Create(first): %v", err)
	}
	second := fullAlarmIn("tok-v2-second", 2) // different token, identical trip-identity fields
	if _, err := repo.Create(ctx, second, 0, base); err != nil {
		t.Fatalf("Create(second): %v, want no error (V2 never dedupes)", err)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("List() = %d alarms, want 2", len(list))
	}
}

// testDeleteByTokenReports204Contract asserts Delete succeeds and actually
// removes a known (region, token) row, and reports alarms.ErrNotFound for an
// unknown one -- the distinction the HTTP handler needs to return 204 vs 404.
func testDeleteByTokenReports204Contract(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Delete(ctx, 1, "ghost"); !errors.Is(err, alarms.ErrNotFound) {
		t.Errorf("Delete(unknown) = %v, want alarms.ErrNotFound", err)
	}

	in := fullAlarmIn("tok-delete", 2)
	if _, err := repo.Create(ctx, in, 0, base); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := repo.Delete(ctx, 1, "tok-delete"); err != nil {
		t.Fatalf("Delete(known) = %v, want nil", err)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("List() after Delete = %d alarms, want 0 (really gone)", len(list))
	}
}

// testFailureCounterIncrementsAndResets asserts RecordFailure returns the
// new streak on each call (1, 2, 3, ...) and that ResetFailures brings the
// next RecordFailure back to 1.
func testFailureCounterIncrementsAndResets(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	in := fullAlarmIn("tok-failures", 2)
	created, err := repo.Create(ctx, in, 0, base)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	for i, want := range []int64{1, 2, 3} {
		got, recErr := repo.RecordFailure(ctx, created.ID)
		if recErr != nil {
			t.Fatalf("RecordFailure(%d): %v", i, recErr)
		}
		if got != want {
			t.Fatalf("RecordFailure(%d) = %d, want %d", i, got, want)
		}
	}

	if resetErr := repo.ResetFailures(ctx, created.ID); resetErr != nil {
		t.Fatalf("ResetFailures: %v", resetErr)
	}

	got, err := repo.RecordFailure(ctx, created.ID)
	if err != nil {
		t.Fatalf("RecordFailure(after reset): %v", err)
	}
	if got != 1 {
		t.Fatalf("RecordFailure(after reset) = %d, want 1", got)
	}
}

// testServiceDateBeyond32Bit asserts that a ServiceDate value beyond the
// 32-bit signed boundary round-trips exactly: service_date is epoch
// MILLISECONDS client data, so ordinary present-day values already exceed
// 1<<31, and any adapter storing it in anything narrower than a 64-bit
// column silently truncates.
func testServiceDateBeyond32Bit(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	const want = (int64(1) << 32) + 123456789 // well beyond the 32-bit signed boundary

	in := fullAlarmIn("tok-service-date", 2)
	in.ServiceDate = want
	if _, err := repo.Create(ctx, in, 0, base); err != nil {
		t.Fatalf("Create: %v", err)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := findAlarmByToken(t, list, "tok-service-date")
	if got.ServiceDate != want {
		t.Errorf("ServiceDate = %d, want %d", got.ServiceDate, want)
	}
}

// testAlarmRegionCascade asserts Delete is scoped by region_id: a token
// registered in region 1 cannot be deleted by naming region 2, since
// regions.Repository has no delete operation to exercise FK cascade
// directly -- this is the region-scoping guarantee Delete must uphold
// instead.
func testAlarmRegionCascade(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)

	in := fullAlarmIn("tok-cascade", 2)
	if _, err := repo.Create(ctx, in, 0, base); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := repo.Delete(ctx, 2, "tok-cascade"); !errors.Is(err, alarms.ErrNotFound) {
		t.Errorf("Delete(wrong region) = %v, want alarms.ErrNotFound (must not delete across regions)", err)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("List() after cross-region Delete attempt = %d alarms, want 1 (row must survive)", len(list))
	}

	if err := repo.Delete(ctx, 1, "tok-cascade"); err != nil {
		t.Fatalf("Delete(correct region) = %v, want nil", err)
	}
}

// testDeleteByIDTreatsMissingAsSuccess asserts DeleteByID reports no error
// for an id that does not exist: the scheduler may race a rider's cancel
// against its own sweep, and the row being gone is the goal either way, not
// an error condition.
func testDeleteByIDTreatsMissingAsSuccess(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	const unknownID = 999999
	if err := repo.DeleteByID(ctx, unknownID); err != nil {
		t.Errorf("DeleteByID(unknown) = %v, want nil", err)
	}

	in := fullAlarmIn("tok-delete-by-id", 2)
	created, err := repo.Create(ctx, in, 0, base)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if deleteErr := repo.DeleteByID(ctx, created.ID); deleteErr != nil {
		t.Fatalf("DeleteByID(known): %v, want nil", deleteErr)
	}
	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("List() after DeleteByID = %d alarms, want 0 (really gone)", len(list))
	}

	// Deleting the same id again must still report no error.
	if err := repo.DeleteByID(ctx, created.ID); err != nil {
		t.Errorf("DeleteByID(already gone) = %v, want nil", err)
	}
}

// testAlarmRegionScopedReads pins the tenancy fence the admin API leans on:
// the region is a query condition, not something a handler compares after
// the fact (design spec section 3.2).
func testAlarmRegionScopedReads(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	seedAlarmRegions(t, regionRepo) // reuse this file's existing region seeder

	inA, err := repo.Create(ctx, alarms.NewAlarm{
		RegionID: 0, Token: "tok-a", APIVersion: 2, UserPushID: "u1",
		OperatingSystem: "ios", StopID: "s1", SecondsBefore: 600, Message: "a",
	}, 0, base)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	inB, err := repo.Create(ctx, alarms.NewAlarm{
		RegionID: 1, Token: "tok-b", APIVersion: 2, UserPushID: "u2",
		OperatingSystem: "android", StopID: "s2", SecondsBefore: 600, Message: "b",
	}, 0, base.Add(time.Minute))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	listed, err := repo.ListByRegion(ctx, 0)
	if err != nil {
		t.Fatalf("ListByRegion: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != inA.ID {
		t.Fatalf("ListByRegion(0) = %+v, want only alarm %d", listed, inA.ID)
	}

	got, err := repo.GetInRegion(ctx, 0, inA.ID)
	if err != nil {
		t.Fatalf("GetInRegion: %v", err)
	}
	if got.Token != "tok-a" {
		t.Errorf("GetInRegion token = %q, want tok-a", got.Token)
	}
	// The whole point: an alarm that exists, addressed through the wrong
	// region, is indistinguishable from one that does not exist.
	if _, err := repo.GetInRegion(ctx, 0, inB.ID); !errors.Is(err, alarms.ErrNotFound) {
		t.Errorf("GetInRegion across regions: err = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetInRegion(ctx, 0, 99999); !errors.Is(err, alarms.ErrNotFound) {
		t.Errorf("GetInRegion unknown id: err = %v, want ErrNotFound", err)
	}
}

// testDeferHidesAlarmFromListDue pins the due-window contract the scheduler
// relies on (spec section 5.3, section 12): a fresh alarm is due at once
// (CheckAfter is the zero instant, so ListDue at any now returns it); after
// Defer(until) it is absent from ListDue for every now before until and
// present again for now == until and later; and List still returns it
// throughout, because deferral is scheduler bookkeeping, not a lifecycle
// state the admin API should hide.
func testDeferHidesAlarmFromListDue(t *testing.T, newStore newAlarmStoreFunc) {
	const token = "tok-defer"
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	created, err := repo.Create(ctx, fullAlarmIn(token, 2), 0, base)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !created.CheckAfter.IsZero() {
		t.Errorf("Create() CheckAfter = %v, want the zero instant (due at once)", created.CheckAfter)
	}

	due, err := repo.ListDue(ctx, base, 100)
	if err != nil {
		t.Fatalf("ListDue(base): %v", err)
	}
	findAlarmByToken(t, due, token)

	until := base.Add(90 * time.Minute)
	if deferErr := repo.Defer(ctx, created.ID, until); deferErr != nil {
		t.Fatalf("Defer: %v", deferErr)
	}

	for _, now := range []time.Time{base, until.Add(-time.Second)} {
		got, listErr := repo.ListDue(ctx, now, 100)
		if listErr != nil {
			t.Fatalf("ListDue(%v): %v", now, listErr)
		}
		if len(got) != 0 {
			t.Errorf("ListDue(%v) = %d alarms, want 0 (deferred until %v)", now, len(got), until)
		}
	}
	for _, now := range []time.Time{until, until.Add(time.Hour)} {
		got, listErr := repo.ListDue(ctx, now, 100)
		if listErr != nil {
			t.Fatalf("ListDue(%v): %v", now, listErr)
		}
		a := findAlarmByToken(t, got, token)
		if !a.CheckAfter.Equal(until) {
			t.Errorf("CheckAfter = %v, want %v", a.CheckAfter, until)
		}
	}

	all, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	findAlarmByToken(t, all, token)

	// Defer on a vanished row is not an error: the sweep can race the
	// rider's own cancel, same as DeleteByID.
	if deferErr := repo.Defer(ctx, created.ID+1000, until); deferErr != nil {
		t.Errorf("Defer(missing) = %v, want nil", deferErr)
	}
}

func testAlarmQueueSummary(t *testing.T, newStore newAlarmStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := t.Context()
	seedAlarmRegions(t, regionRepo)
	input := fullAlarmIn("summary-ready", 2)
	if _, err := repo.Create(ctx, input, 0, base); err != nil {
		t.Fatal(err)
	}
	input.Token = "summary-deferred"
	deferred, err := repo.Create(ctx, input, 0, base)
	if err != nil {
		t.Fatal(err)
	}
	until := base.Add(time.Minute)
	if deferErr := repo.Defer(ctx, deferred.ID, until); deferErr != nil {
		t.Fatal(deferErr)
	}
	if _, recordErr := repo.RecordFailure(ctx, deferred.ID); recordErr != nil {
		t.Fatal(recordErr)
	}
	got, err := repo.QueueSummary(ctx, input.RegionID, base)
	if err != nil || got.Total != 2 || got.Due != 1 || got.Failing != 1 ||
		got.NextDeferredCheck == nil || !got.NextDeferredCheck.Equal(until) {
		t.Fatalf("summary = %+v, %v; want 2 total, 1 due, 1 failing and a check at %s", got, err, until)
	}
	got, err = repo.QueueSummary(ctx, input.RegionID, until)
	if err != nil || got.Total != 2 || got.Due != 2 || got.Failing != 1 || got.NextDeferredCheck != nil {
		t.Errorf("summary at boundary = %+v, %v; want both due and no deferred check", got, err)
	}
}
