package storetest

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
)

// testLAAdminSnapshotFilters pins every SnapshotWithActive filter value, not
// only failing+production: State "stale" and "failing" each alone and with
// both APNs environments, either environment alone, and a stale+sandbox
// page past the first row. A row last pushed exactly at staleBefore is not
// stale. The fixture has a row in each stale/failing/sandbox combination
// the filters must tell apart, plus expired and other-region rows no filter
// may match. The summary is the unfiltered region in every case.
func testLAAdminSnapshotFilters(t *testing.T, newStore newLiveActivityStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	now := base.Add(time.Hour)
	staleBefore := now.Add(-2 * time.Minute)

	type seed struct {
		name     string
		sandbox  bool
		pushedAt *time.Time // nil = never pushed, so age runs from creation
		failing  bool
		region   int64
		expires  time.Time
	}
	tenAgo, oneAgo, edge := now.Add(-10*time.Minute), now.Add(-time.Minute), staleBefore
	seeds := []seed{
		// stale: never pushed, created at base.
		{name: "stale-sandbox", sandbox: true},
		{name: "stale-prod", sandbox: false},
		// fresh.
		{name: "fresh-sandbox", sandbox: true, pushedAt: &oneAgo},
		{name: "fresh-prod-failing", sandbox: false, pushedAt: &oneAgo, failing: true},
		// stale and failing.
		{name: "stale-sandbox-failing", sandbox: true, pushedAt: &tenAgo, failing: true},
		// pushed exactly at staleBefore: not stale (strictly before is).
		{name: "edge-prod", sandbox: false, pushedAt: &edge},
		// stale, failing, sandbox, but expired or in another region.
		{name: "expired", sandbox: true, failing: true, expires: now},
		{name: "foreign", sandbox: true, failing: true, region: 2},
	}
	ids := map[string]int64{}
	for i, s := range seeds {
		in := fullLAIn("tok-"+s.name, "act-"+s.name)
		in.APNSSandbox = s.sandbox
		in.ExpiresAt = now.Add(time.Hour)
		if !s.expires.IsZero() {
			in.ExpiresAt = s.expires
		}
		if s.region != 0 {
			in.RegionID = s.region
		}
		// Created a minute apart in seed order, so newest-first is reverse
		// seed order.
		la, err := repo.Upsert(ctx, in, base.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatalf("Upsert(%s): %v", s.name, err)
		}
		if s.pushedAt != nil {
			if ok, pushErr := repo.RecordPush(ctx, la.ID, la.Revision, liveactivities.EmptyContentState(), *s.pushedAt); pushErr != nil || !ok {
				t.Fatalf("RecordPush(%s) = %v, %v", s.name, ok, pushErr)
			}
		}
		if s.failing {
			if _, ok, failErr := repo.RecordFailure(ctx, la.ID, la.Revision); failErr != nil || !ok {
				t.Fatalf("RecordFailure(%s) = %v, %v", s.name, ok, failErr)
			}
		}
		ids[s.name] = la.ID
	}

	wantSummary := liveactivities.Snapshot{Active: 6, Stale: 3, Failing: 2, Sandbox: 3}
	sandbox, production := true, false
	for _, tc := range []struct {
		name    string
		request liveactivities.ActivePageRequest
		want    []string
		total   int64
	}{
		{"stale", liveactivities.ActivePageRequest{State: "stale"},
			[]string{"stale-sandbox-failing", "stale-prod", "stale-sandbox"}, 3},
		{"stale sandbox", liveactivities.ActivePageRequest{State: "stale", APNSSandbox: &sandbox},
			[]string{"stale-sandbox-failing", "stale-sandbox"}, 2},
		{"stale production", liveactivities.ActivePageRequest{State: "stale", APNSSandbox: &production},
			[]string{"stale-prod"}, 1},
		{"failing", liveactivities.ActivePageRequest{State: "failing"},
			[]string{"stale-sandbox-failing", "fresh-prod-failing"}, 2},
		{"failing sandbox", liveactivities.ActivePageRequest{State: "failing", APNSSandbox: &sandbox},
			[]string{"stale-sandbox-failing"}, 1},
		{"failing production", liveactivities.ActivePageRequest{State: "failing", APNSSandbox: &production},
			[]string{"fresh-prod-failing"}, 1},
		{"sandbox", liveactivities.ActivePageRequest{APNSSandbox: &sandbox},
			[]string{"stale-sandbox-failing", "fresh-sandbox", "stale-sandbox"}, 3},
		{"production", liveactivities.ActivePageRequest{APNSSandbox: &production},
			[]string{"edge-prod", "fresh-prod-failing", "stale-prod"}, 3},
		{"stale sandbox second page", liveactivities.ActivePageRequest{State: "stale", APNSSandbox: &sandbox, Limit: 1, Offset: 1},
			[]string{"stale-sandbox"}, 2},
	} {
		if tc.request.Limit == 0 {
			tc.request.Limit = 10
		}
		got, err := repo.SnapshotWithActive(ctx, 1, now, staleBefore, tc.request)
		if err != nil {
			t.Fatalf("%s: SnapshotWithActive: %v", tc.name, err)
		}
		wantIDs := make([]int64, 0, len(tc.want))
		for _, name := range tc.want {
			wantIDs = append(wantIDs, ids[name])
		}
		gotIDs := make([]int64, 0, len(got.Activities))
		for _, la := range got.Activities {
			gotIDs = append(gotIDs, la.ID)
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Errorf("%s: page ids = %v, want %v (%v)", tc.name, gotIDs, wantIDs, tc.want)
		}
		if got.Matching != tc.total {
			t.Errorf("%s: Matching = %d, want %d", tc.name, got.Matching, tc.total)
		}
		if got.Snapshot != wantSummary {
			t.Errorf("%s: Snapshot = %+v, want unfiltered %+v", tc.name, got.Snapshot, wantSummary)
		}
	}

	// The filters are region-scoped: region 2's only row is stale, failing
	// and sandbox, and region 3 has none.
	for _, region := range []int64{2, 3} {
		want := int64(1)
		if region == 3 {
			want = 0
		}
		got, err := repo.SnapshotWithActive(ctx, region, now, staleBefore,
			liveactivities.ActivePageRequest{State: "stale", APNSSandbox: &sandbox, Limit: 10})
		if err != nil || got.Matching != want || len(got.Activities) != int(want) {
			t.Errorf("SnapshotWithActive(%d, stale sandbox) = (%+v, %v), want %d matching", region, got, err, want)
		}
	}
}
