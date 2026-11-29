package storetest

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// DeliveryStores is what a delivery subtest needs: the delivery repository
// plus the region, alert and alert push repositories its rows reference,
// all backed by one store.
type DeliveryStores struct {
	Deliveries  deliveries.Repository
	Regions     regions.Repository
	Alerts      alerts.Repository
	AlertPushes alertpush.Repository
}

type newDeliveryStoreFunc func(*testing.T) DeliveryStores

// RunDeliveryRepository exercises a deliveries.Repository against the
// behavioral contract every engine must satisfy.
func RunDeliveryRepository(t *testing.T, newStore newDeliveryStoreFunc) {
	t.Helper()
	t.Run("RecordListAndFilter", func(t *testing.T) { testDeliveryRecordListFilter(t, newStore) })
	t.Run("MarkFailedByNotifID", func(t *testing.T) { testDeliveryMarkFailedByNotifID(t, newStore) })
	t.Run("MarkFailedByAlertToken", func(t *testing.T) { testDeliveryMarkFailedByAlertToken(t, newStore) })
	t.Run("Prune", func(t *testing.T) { testDeliveryPrune(t, newStore) })
	t.Run("BucketsAndReasons", func(t *testing.T) { testDeliveryBucketsAndReasons(t, newStore) })
}

func deliveryIDs(rows []deliveries.Row) []int64 {
	out := make([]int64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// recordAt records ds at one instant, failing the test on error, and
// returns the rows read back newest first.
func recordAt(t *testing.T, repo deliveries.Repository, at time.Time, ds ...deliveries.Delivery) {
	t.Helper()
	if err := repo.Record(context.Background(), ds, at); err != nil {
		t.Fatalf("Record: %v", err)
	}
}

func testDeliveryRecordListFilter(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	putStoretestRegion(t, st.Regions, 2)
	repo := st.Deliveries

	recordAt(t, repo, base,
		deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS,
			Status: deliveries.StatusSubmitted, NotifID: "n-1", TokenSuffix: "aaaa1111"})
	recordAt(t, repo, base.Add(time.Minute),
		deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformAndroid,
			Status: deliveries.StatusFailed, ErrorMessage: "BadDeviceToken", NotifID: "n-2", TokenSuffix: "bbbb2222"},
		deliveries.Delivery{RegionID: 1, Kind: deliveries.KindLiveActivityUpdate, Platform: deliveries.PlatformIOS,
			Status: deliveries.StatusErrored, ErrorMessage: "push: gorush request failed: timed out", NotifID: "n-3", TokenSuffix: "cccc3333"})
	recordAt(t, repo, base.Add(2*time.Minute),
		deliveries.Delivery{RegionID: 2, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS,
			Status: deliveries.StatusFailed, ErrorMessage: "BadDeviceToken", NotifID: "n-4", TokenSuffix: "dddd4444"})

	all, err := repo.List(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("List(region 1) = %d rows, want 3", len(all))
	}
	// Newest first; rows written in one Record share an instant, so id
	// breaks the tie.
	if all[0].NotifID != "n-3" || all[1].NotifID != "n-2" || all[2].NotifID != "n-1" {
		t.Fatalf("order = %v, want n-3 n-2 n-1", []string{all[0].NotifID, all[1].NotifID, all[2].NotifID})
	}
	got := all[1]
	want := deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformAndroid,
		Status: deliveries.StatusFailed, ErrorMessage: "BadDeviceToken", NotifID: "n-2", TokenSuffix: "bbbb2222"}
	if !reflect.DeepEqual(got.Delivery, want) || !got.CreatedAt.Equal(base.Add(time.Minute)) || !got.UpdatedAt.Equal(base.Add(time.Minute)) {
		t.Errorf("row = %+v, want %+v at %v", got, want, base.Add(time.Minute))
	}

	for _, tc := range []struct {
		name string
		f    deliveries.Filter
		want []string
	}{
		{"undelivered", deliveries.Filter{Status: deliveries.StatusUndelivered}, []string{"n-3", "n-2"}},
		{"one status", deliveries.Filter{Status: string(deliveries.StatusErrored)}, []string{"n-3"}},
		{"platform", deliveries.Filter{Platform: deliveries.PlatformAndroid}, []string{"n-2"}},
		{"kind", deliveries.Filter{Kind: deliveries.KindLiveActivityUpdate}, []string{"n-3"}},
		{"q matches error case-insensitively", deliveries.Filter{Query: "baddevice"}, []string{"n-2"}},
		{"q matches token suffix", deliveries.Filter{Query: "AAAA11"}, []string{"n-1"}},
		{"q with LIKE metacharacters is literal", deliveries.Filter{Query: "%"}, nil},
		{"since", deliveries.Filter{Since: ptr(base.Add(time.Minute))}, []string{"n-3", "n-2"}},
		{"until", deliveries.Filter{Until: ptr(base)}, []string{"n-1"}},
	} {
		tc.f.RegionID = 1
		rows, listErr := repo.List(ctx, tc.f, 10, 0)
		if listErr != nil {
			t.Fatalf("%s: %v", tc.name, listErr)
		}
		var ids []string
		for _, r := range rows {
			ids = append(ids, r.NotifID)
		}
		if fmt.Sprint(ids) != fmt.Sprint(tc.want) {
			t.Errorf("%s: List = %v, want %v", tc.name, ids, tc.want)
		}
		n, countErr := repo.Count(ctx, tc.f)
		if countErr != nil || n != int64(len(tc.want)) {
			t.Errorf("%s: Count = %d, %v; want %d", tc.name, n, countErr, len(tc.want))
		}
	}

	page, err := repo.List(ctx, deliveries.Filter{RegionID: 1}, 1, 1)
	if err != nil || len(page) != 1 || page[0].NotifID != "n-2" {
		t.Errorf("List(limit 1, offset 1) = %v, %v; want [n-2]", deliveryIDs(page), err)
	}
}

func testDeliveryMarkFailedByNotifID(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	repo := st.Deliveries
	recordAt(t, repo, base,
		deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS, Status: deliveries.StatusSubmitted, NotifID: "sub"},
		deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS, Status: deliveries.StatusErrored, ErrorMessage: "boom", NotifID: "err"})

	ok, err := repo.MarkFailedByNotifID(ctx, "sub", "Unregistered", base.Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("MarkFailedByNotifID(sub) = %v, %v; want true", ok, err)
	}
	for _, tc := range []struct{ notif, why string }{
		{"sub", "a second bounce overwrote a row already failed"},
		{"err", "feedback overwrote an errored row"},
		{"unknown", "an unknown notif_id matched a row"},
	} {
		if again, markErr := repo.MarkFailedByNotifID(ctx, tc.notif, "Again", base.Add(2*time.Minute)); markErr != nil || again {
			t.Errorf("%s (matched=%v, err=%v)", tc.why, again, markErr)
		}
	}
	rows, err := repo.List(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		switch r.NotifID {
		case "sub":
			if r.Status != deliveries.StatusFailed || r.ErrorMessage != "Unregistered" || !r.UpdatedAt.Equal(base.Add(time.Minute)) {
				t.Errorf("flipped row = %+v", r)
			}
		case "err":
			if r.Status != deliveries.StatusErrored || r.ErrorMessage != "boom" {
				t.Errorf("errored row changed: %+v", r)
			}
		}
	}

	// notif_id is unique when set; any number of rows may carry none.
	if err := repo.Record(ctx, []deliveries.Delivery{{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS,
		Status: deliveries.StatusSubmitted, NotifID: "sub"}}, base); err == nil {
		t.Error("a duplicate notif_id was accepted")
	}
	recordAt(t, repo, base,
		deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlert, Platform: deliveries.PlatformIOS, Status: deliveries.StatusSubmitted},
		deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlert, Platform: deliveries.PlatformIOS, Status: deliveries.StatusSubmitted})
}

func testDeliveryMarkFailedByAlertToken(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	a := seedPushAlert(t, st.Alerts, st.Regions, 1)
	p := createPush(t, st.AlertPushes, a, base)
	other := createPush(t, st.AlertPushes, seedPushAlert(t, st.Alerts, st.Regions, 1), base)
	hash := deliveries.TokenHash("tok-1")
	row := func(pushID int64, h string) deliveries.Delivery {
		return deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlert, Platform: deliveries.PlatformIOS,
			Status: deliveries.StatusSubmitted, AlertPushID: &pushID, TokenSuffix: "suffix", TokenHash: h}
	}
	// The same token sent twice (a resumed page) and once by another push.
	recordAt(t, st.Deliveries, base, row(p.ID, hash))
	recordAt(t, st.Deliveries, base.Add(time.Minute), row(p.ID, hash), row(other.ID, hash), row(p.ID, deliveries.TokenHash("tok-2")))

	ok, err := st.Deliveries.MarkFailedByAlertToken(ctx, p.ID, hash, "BadDeviceToken", base.Add(2*time.Minute))
	if err != nil || !ok {
		t.Fatalf("MarkFailedByAlertToken = %v, %v; want true", ok, err)
	}
	rows, err := st.Deliveries.List(ctx, deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusFailed)}, 10, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("failed rows = %+v, %v; want exactly one", rows, err)
	}
	if rows[0].AlertPushID == nil || *rows[0].AlertPushID != p.ID || !rows[0].CreatedAt.Equal(base.Add(time.Minute)) || rows[0].ErrorMessage != "BadDeviceToken" {
		t.Errorf("flipped %+v, want the newest row of push %d", rows[0], p.ID)
	}
	if matched, markErr := st.Deliveries.MarkFailedByAlertToken(ctx, p.ID, deliveries.TokenHash("never-sent"), "x", base); markErr != nil || matched {
		t.Errorf("a token the push never sent matched a row (err=%v)", markErr)
	}

	// Deleting the alert cascades its pushes; the delivery history stays,
	// unlinked.
	if delErr := st.Alerts.Delete(ctx, a.ID); delErr != nil {
		t.Fatal(delErr)
	}
	n, err := st.Deliveries.Count(ctx, deliveries.Filter{RegionID: 1})
	if err != nil || n != 4 {
		t.Fatalf("rows after the alert was deleted = %d, %v; want 4", n, err)
	}
	rows, err = st.Deliveries.List(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.AlertPushID != nil && *r.AlertPushID == p.ID {
			t.Errorf("row %d still links deleted push %d", r.ID, p.ID)
		}
	}
}

func testDeliveryPrune(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	d := deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS, Status: deliveries.StatusSubmitted}
	recordAt(t, st.Deliveries, base.Add(-31*24*time.Hour), d)
	recordAt(t, st.Deliveries, base.Add(-29*24*time.Hour), d)
	n, err := st.Deliveries.Prune(ctx, base.Add(-deliveries.Retention))
	if err != nil || n != 1 {
		t.Fatalf("Prune = %d, %v; want 1", n, err)
	}
	if left, countErr := st.Deliveries.Count(ctx, deliveries.Filter{RegionID: 1}); countErr != nil || left != 1 {
		t.Errorf("rows left = %d, %v; want 1", left, countErr)
	}
}

func testDeliveryBucketsAndReasons(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	putStoretestRegion(t, st.Regions, 2)
	repo := st.Deliveries
	d := func(region int64, kind deliveries.Kind, status deliveries.Status, msg string) deliveries.Delivery {
		return deliveries.Delivery{RegionID: region, Kind: kind, Platform: deliveries.PlatformIOS, Status: status, ErrorMessage: msg}
	}
	recordAt(t, repo, base,
		d(1, deliveries.KindAlarm, deliveries.StatusSubmitted, ""),
		d(1, deliveries.KindAlarm, deliveries.StatusSubmitted, ""),
		d(1, deliveries.KindAlarm, deliveries.StatusFailed, "BadDeviceToken"))
	recordAt(t, repo, base.Add(7*time.Minute),
		d(1, deliveries.KindLiveActivityUpdate, deliveries.StatusErrored, ""),
		d(1, deliveries.KindLiveActivityEnd, deliveries.StatusFailed, "BadDeviceToken"),
		d(1, deliveries.KindAlarm, deliveries.StatusFailed, "BadDeviceToken"))
	recordAt(t, repo, base.Add(-time.Minute), d(1, deliveries.KindAlarm, deliveries.StatusFailed, "Before window"))
	recordAt(t, repo, base, d(2, deliveries.KindAlarm, deliveries.StatusFailed, "Other region"))

	since, until := base, base.Add(10*time.Minute)
	got, err := repo.Buckets(ctx, 1, since, until, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b0, b1 := base.Unix()/300, base.Add(7*time.Minute).Unix()/300
	want := map[string]int64{
		fmt.Sprintf("%d/ios/alarm/submitted", b0):              2,
		fmt.Sprintf("%d/ios/alarm/failed", b0):                 1,
		fmt.Sprintf("%d/ios/live_activity_update/errored", b1): 1,
		fmt.Sprintf("%d/ios/live_activity_end/failed", b1):     1,
		fmt.Sprintf("%d/ios/alarm/failed", b1):                 1,
	}
	have := map[string]int64{}
	for _, c := range got {
		have[fmt.Sprintf("%d/%s/%s/%s", c.Bucket, c.Platform, c.Kind, c.Status)] = c.N
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("Buckets = %v, want %v", have, want)
	}

	reasons, err := repo.TopReasons(ctx, 1, since, until, false, 8)
	if err != nil {
		t.Fatal(err)
	}
	if want := []deliveries.ReasonCount{{Reason: "BadDeviceToken", Count: 3}, {Reason: "errored", Count: 1}}; !reflect.DeepEqual(reasons, want) {
		t.Errorf("TopReasons = %+v, want %+v", reasons, want)
	}
	if one, oneErr := repo.TopReasons(ctx, 1, since, until, false, 1); oneErr != nil || len(one) != 1 {
		t.Errorf("TopReasons(limit 1) = %+v, %v", one, oneErr)
	}
	live, err := repo.TopReasons(ctx, 1, since, until, true, 8)
	if err != nil {
		t.Fatal(err)
	}
	if want := []deliveries.ReasonCount{{Reason: "BadDeviceToken", Count: 1}, {Reason: "errored", Count: 1}}; !reflect.DeepEqual(live, want) {
		t.Errorf("TopReasons(live only) = %+v, want %+v", live, want)
	}
}
