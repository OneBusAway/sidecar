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
	t.Run("MarkByNotifID", func(t *testing.T) { testDeliveryMarkFailedByNotifID(t, newStore) })
	t.Run("MarkAlertTokens", func(t *testing.T) { testDeliveryMarkFailedByAlertToken(t, newStore) })
	t.Run("PruneBatch", func(t *testing.T) { testDeliveryPrune(t, newStore) })
	t.Run("RecordHonorsAt", func(t *testing.T) { testDeliveryRecordHonorsAt(t, newStore) })
	t.Run("BucketsAndReasons", func(t *testing.T) { testDeliveryBucketsAndReasons(t, newStore) })
	t.Run("APNSEnvironmentFilter", func(t *testing.T) { testDeliveryAPNSEnvironmentFilter(t, newStore) })
	t.Run("ExportSnapshot", func(t *testing.T) { testDeliveryExportSnapshot(t, newStore) })
	t.Run("FractionalSince", func(t *testing.T) { testDeliveryFractionalSince(t, newStore) })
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

	all, allTotal, err := repo.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if allTotal != 3 || len(all) != 3 {
		t.Fatalf("ListWithCount(region 1) = (%d rows, total %d), want 3", len(all), allTotal)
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
		rows, total, listErr := repo.ListWithCount(ctx, tc.f, 10, 0)
		if listErr != nil {
			t.Fatalf("%s: %v", tc.name, listErr)
		}
		var ids []string
		for _, r := range rows {
			ids = append(ids, r.NotifID)
		}
		if fmt.Sprint(ids) != fmt.Sprint(tc.want) {
			t.Errorf("%s: ListWithCount rows = %v, want %v", tc.name, ids, tc.want)
		}
		if total != int64(len(tc.want)) {
			t.Errorf("%s: ListWithCount total = %d; want %d", tc.name, total, len(tc.want))
		}
	}

	page, pageTotal, err := repo.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 1, 1)
	if err != nil || pageTotal != 3 || len(page) != 1 || page[0].NotifID != "n-2" {
		t.Errorf("ListWithCount(limit 1, offset 1) = (%v, %d, %v); want ([n-2], 3)", deliveryIDs(page), pageTotal, err)
	}
	empty, emptyTotal, err := repo.ListWithCount(ctx, deliveries.Filter{RegionID: 3}, 10, 0)
	if err != nil || emptyTotal != 0 || len(empty) != 0 {
		t.Errorf("ListWithCount(region 3) = (%v, %d, %v); want empty, 0", deliveryIDs(empty), emptyTotal, err)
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

	ok, err := repo.MarkByNotifID(ctx, "sub", deliveries.StatusFailed, "Unregistered", base.Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("MarkByNotifID(sub) = %v, %v; want true", ok, err)
	}
	for _, tc := range []struct{ notif, why string }{
		{"sub", "a second bounce overwrote a row already failed"},
		{"err", "feedback overwrote an errored row"},
		{"unknown", "an unknown notif_id matched a row"},
	} {
		if again, markErr := repo.MarkByNotifID(ctx, tc.notif, deliveries.StatusErrored, "Again", base.Add(2*time.Minute)); markErr != nil || again {
			t.Errorf("%s (matched=%v, err=%v)", tc.why, again, markErr)
		}
	}
	rows, _, err := repo.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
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

	moved, err := st.Deliveries.MarkAlertTokens(ctx, p.ID, []deliveries.TokenOutcome{
		{Hash: hash, Status: deliveries.StatusFailed, Reason: "BadDeviceToken"},
		{Hash: deliveries.TokenHash("never-sent"), Status: deliveries.StatusFailed, Reason: "x"},
	}, base.Add(2*time.Minute))
	if err != nil || moved != 1 {
		t.Fatalf("MarkAlertTokens = %d, %v; want 1 (a token the push never sent matches nothing)", moved, err)
	}
	rows, _, err := st.Deliveries.ListWithCount(ctx, deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusFailed)}, 10, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("failed rows = %+v, %v; want exactly one", rows, err)
	}
	if rows[0].AlertPushID == nil || *rows[0].AlertPushID != p.ID || !rows[0].CreatedAt.Equal(base.Add(time.Minute)) || rows[0].ErrorMessage != "BadDeviceToken" {
		t.Errorf("flipped %+v, want the newest row of push %d", rows[0], p.ID)
	}
	// The same outcome again flips the older row (the resumed page's first
	// send), never the one already failed.
	if moved, err = st.Deliveries.MarkAlertTokens(ctx, p.ID, []deliveries.TokenOutcome{{Hash: hash, Status: deliveries.StatusErrored, Reason: "e"}}, base); err != nil || moved != 1 {
		t.Errorf("second MarkAlertTokens = %d, %v; want 1", moved, err)
	}

	// Deleting the alert cascades its pushes; the delivery history stays,
	// unlinked.
	if delErr := st.Alerts.Delete(ctx, a.ID); delErr != nil {
		t.Fatal(delErr)
	}
	rows, n, err := st.Deliveries.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil || n != 4 {
		t.Fatalf("rows after the alert was deleted = (%d, %d), %v; want 4", len(rows), n, err)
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
	recordAt(t, st.Deliveries, base.Add(-32*24*time.Hour), d, d)
	n, err := st.Deliveries.PruneBatch(ctx, base.Add(-deliveries.Retention), 2)
	if err != nil || n != 2 {
		t.Fatalf("PruneBatch(limit 2) = %d, %v; want 2", n, err)
	}
	if n, err = st.Deliveries.PruneBatch(ctx, base.Add(-deliveries.Retention), 2); err != nil || n != 1 {
		t.Fatalf("second PruneBatch = %d, %v; want the last old row", n, err)
	}
	if _, left, countErr := st.Deliveries.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 1, 0); countErr != nil || left != 1 {
		t.Errorf("rows left = %d, %v; want 1", left, countErr)
	}
}

// testDeliveryRecordHonorsAt: a row's At is its created_at, so rows queued
// at different instants and written in one batch keep their own times.
func testDeliveryRecordHonorsAt(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	d := deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS,
		Status: deliveries.StatusSubmitted, At: base.Add(-time.Hour)}
	recordAt(t, st.Deliveries, base, d)
	rows, _, err := st.Deliveries.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 1, 0)
	if err != nil || len(rows) != 1 || !rows[0].CreatedAt.Equal(base.Add(-time.Hour)) {
		t.Fatalf("rows = %+v, %v; want created_at from At", rows, err)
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
	in, err := repo.SummaryInputs(ctx, 1, since, until, 5*time.Minute, 8, "")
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
	for _, c := range in.Counts {
		have[fmt.Sprintf("%d/%s/%s/%s", c.Bucket, c.Platform, c.Kind, c.Status)] = c.N
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("SummaryInputs.Counts = %v, want %v", have, want)
	}

	if want := []deliveries.ReasonCount{{Reason: "BadDeviceToken", Count: 3}, {Reason: "errored", Count: 1}}; !reflect.DeepEqual(in.Reasons, want) {
		t.Errorf("SummaryInputs.Reasons = %+v, want %+v", in.Reasons, want)
	}
	if want := []deliveries.ReasonCount{{Reason: "BadDeviceToken", Count: 1}, {Reason: "errored", Count: 1}}; !reflect.DeepEqual(in.LiveReasons, want) {
		t.Errorf("SummaryInputs.LiveReasons = %+v, want %+v", in.LiveReasons, want)
	}
	if one, oneErr := repo.SummaryInputs(ctx, 1, since, until, 5*time.Minute, 1, ""); oneErr != nil || len(one.Reasons) != 1 || len(one.LiveReasons) != 1 {
		t.Errorf("SummaryInputs(reasonLimit 1) = (%+v, %+v), %v", one.Reasons, one.LiveReasons, oneErr)
	}
}

// testDeliveryExportSnapshot pins ExportSnapshot's order, its paging across
// rows of the same second, its filters, its isolation from writes made while
// it runs, and the empty page it visits when nothing matches.
func testDeliveryExportSnapshot(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	putStoretestRegion(t, st.Regions, 2)
	d := func(region int64, status deliveries.Status, notifID string) deliveries.Delivery {
		return deliveries.Delivery{RegionID: region, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS, Status: status, NotifID: notifID}
	}
	recordAt(t, st.Deliveries, base,
		d(1, deliveries.StatusFailed, "n-1"),
		d(1, deliveries.StatusFailed, "n-2"),
		d(1, deliveries.StatusSubmitted, "other-status"),
		d(2, deliveries.StatusFailed, "other-region"),
		d(1, deliveries.StatusFailed, "n-3"))
	recordAt(t, st.Deliveries, base.Add(time.Minute),
		d(1, deliveries.StatusFailed, "n-4"),
		d(1, deliveries.StatusFailed, "n-5"))

	var pages [][]string
	visit := func(rows []deliveries.Row) {
		page := []string{}
		for _, r := range rows {
			page = append(page, r.NotifID)
		}
		pages = append(pages, page)
	}
	f := deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusFailed)}
	err := st.Deliveries.ExportSnapshot(ctx, f, 2, func(rows []deliveries.Row) error {
		if len(pages) == 0 {
			// Older than every row, so only the snapshot keeps it out of the last page.
			late := []deliveries.Delivery{d(1, deliveries.StatusFailed, "late")}
			if err := st.Deliveries.Record(ctx, late, base.Add(-time.Minute)); err != nil {
				return err
			}
		}
		visit(rows)
		return nil
	})
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	// The last page break falls between rows recorded in the same second.
	if want := [][]string{{"n-5", "n-4"}, {"n-3", "n-2"}, {"n-1"}}; !reflect.DeepEqual(pages, want) {
		t.Errorf("ExportSnapshot pages = %v, want %v", pages, want)
	}

	pages = nil
	err = st.Deliveries.ExportSnapshot(ctx, deliveries.Filter{RegionID: 3}, 2, func(rows []deliveries.Row) error {
		visit(rows)
		return nil
	})
	if err != nil {
		t.Fatalf("ExportSnapshot(no rows): %v", err)
	}
	if len(pages) != 1 || len(pages[0]) != 0 {
		t.Errorf("ExportSnapshot(no rows) pages = %v, want one empty page", pages)
	}
}

// testDeliveryFractionalSince: rows carry whole seconds, so a since inside a
// second leaves out the rows of that second in every windowed read.
func testDeliveryFractionalSince(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	d := func(reason string) deliveries.Delivery {
		return deliveries.Delivery{RegionID: 1, Kind: deliveries.KindLiveActivityUpdate, Platform: deliveries.PlatformIOS,
			Status: deliveries.StatusFailed, ErrorMessage: reason}
	}
	recordAt(t, st.Deliveries, base, d("before"))
	recordAt(t, st.Deliveries, base.Add(time.Second), d("after"))
	since, until := base.Add(500*time.Millisecond), base.Add(time.Minute)

	rows, total, err := st.Deliveries.ListWithCount(ctx, deliveries.Filter{RegionID: 1, Since: &since}, 10, 0)
	if err != nil {
		t.Fatalf("ListWithCount: %v", err)
	}
	if len(rows) != 1 || rows[0].ErrorMessage != "after" || total != 1 {
		t.Errorf("ListWithCount = %+v, total %d; want only the row after since", rows, total)
	}

	in, err := st.Deliveries.SummaryInputs(ctx, 1, since, until, time.Second, 8, "")
	if err != nil {
		t.Fatalf("SummaryInputs: %v", err)
	}
	if len(in.Counts) != 1 || in.Counts[0].Bucket != base.Unix()+1 || in.Counts[0].N != 1 {
		t.Errorf("SummaryInputs.Counts = %+v, want one row in bucket %d", in.Counts, base.Unix()+1)
	}
	want := []deliveries.ReasonCount{{Reason: "after", Count: 1}}
	if !reflect.DeepEqual(in.Reasons, want) || !reflect.DeepEqual(in.LiveReasons, want) {
		t.Errorf("SummaryInputs reasons = %+v, live %+v; want %+v for both", in.Reasons, in.LiveReasons, want)
	}
}
