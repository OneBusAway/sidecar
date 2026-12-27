package storetest

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
)

// testDeliveryAPNSEnvironmentFilter pins the APNs environment filter on
// ListWithCount and SummaryInputs. The environment round-trips on the row.
// A nonempty environment matches only iOS rows recorded for it, so Android
// rows and historical iOS rows (both stored with no environment) drop out
// of every filtered read, and it composes with the other filters. An empty
// environment filters nothing.
func testDeliveryAPNSEnvironmentFilter(t *testing.T, newStore newDeliveryStoreFunc) {
	st := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, st.Regions, 1)
	putStoretestRegion(t, st.Regions, 2)
	repo := st.Deliveries
	row := func(notif string, region int64, kind deliveries.Kind, platform deliveries.Platform,
		env deliveries.APNSEnvironment, status deliveries.Status, msg string) deliveries.Delivery {
		return deliveries.Delivery{RegionID: region, Kind: kind, Platform: platform, APNSEnvironment: env,
			Status: status, ErrorMessage: msg, NotifID: notif}
	}
	const (
		ios     = deliveries.PlatformIOS
		android = deliveries.PlatformAndroid
		prod    = deliveries.APNSProduction
		sandbox = deliveries.APNSSandbox
		alarm   = deliveries.KindAlarm
		update  = deliveries.KindLiveActivityUpdate
	)
	recordAt(t, repo, base, row("prod-sub", 1, alarm, ios, prod, deliveries.StatusSubmitted, ""))
	recordAt(t, repo, base.Add(time.Minute),
		row("prod-fail", 1, update, ios, prod, deliveries.StatusFailed, "BadDeviceToken"),
		row("sandbox-fail", 1, update, ios, sandbox, deliveries.StatusFailed, "TopicDisallowed"))
	recordAt(t, repo, base.Add(2*time.Minute),
		row("sandbox-sub", 1, alarm, ios, sandbox, deliveries.StatusSubmitted, ""),
		row("historical", 1, alarm, ios, "", deliveries.StatusFailed, "Unregistered"))
	recordAt(t, repo, base.Add(3*time.Minute),
		row("android", 1, alarm, android, "", deliveries.StatusFailed, "MismatchSenderId"),
		row("foreign", 2, alarm, ios, prod, deliveries.StatusFailed, "BadDeviceToken"))

	for _, tc := range []struct {
		name  string
		f     deliveries.Filter
		limit int
		skip  int
		want  []string
		total int64
	}{
		{"no environment", deliveries.Filter{}, 10, 0,
			[]string{"android", "historical", "sandbox-sub", "sandbox-fail", "prod-fail", "prod-sub"}, 6},
		{"production", deliveries.Filter{APNSEnvironment: prod}, 10, 0, []string{"prod-fail", "prod-sub"}, 2},
		{"sandbox", deliveries.Filter{APNSEnvironment: sandbox}, 10, 0, []string{"sandbox-sub", "sandbox-fail"}, 2},
		{"production undelivered", deliveries.Filter{APNSEnvironment: prod, Status: deliveries.StatusUndelivered}, 10, 0,
			[]string{"prod-fail"}, 1},
		{"sandbox alarm", deliveries.Filter{APNSEnvironment: sandbox, Kind: alarm}, 10, 0, []string{"sandbox-sub"}, 1},
		{"production second page", deliveries.Filter{APNSEnvironment: prod}, 1, 1, []string{"prod-sub"}, 2},
	} {
		tc.f.RegionID = 1
		rows, total, err := repo.ListWithCount(ctx, tc.f, tc.limit, tc.skip)
		if err != nil {
			t.Fatalf("%s: ListWithCount: %v", tc.name, err)
		}
		got := make([]string, 0, len(rows))
		for _, r := range rows {
			got = append(got, r.NotifID)
		}
		if !reflect.DeepEqual(got, tc.want) || total != tc.total {
			t.Errorf("%s: ListWithCount = (%v, total %d), want (%v, total %d)", tc.name, got, total, tc.want, tc.total)
		}
	}
	envs, _, err := repo.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantEnv := map[string]deliveries.APNSEnvironment{
		"prod-sub": prod, "prod-fail": prod, "sandbox-fail": sandbox, "sandbox-sub": sandbox, "historical": "", "android": "",
	}
	for _, r := range envs {
		if r.APNSEnvironment != wantEnv[r.NotifID] {
			t.Errorf("row %s APNSEnvironment = %q, want %q", r.NotifID, r.APNSEnvironment, wantEnv[r.NotifID])
		}
	}

	// Every row lands in one hour-long bucket starting at base (midnight UTC).
	bucket := base.Unix() / 3600
	key := func(kind deliveries.Kind, platform deliveries.Platform, status deliveries.Status) string {
		return fmt.Sprintf("%d/%s/%s/%s", bucket, platform, kind, status)
	}
	for _, tc := range []struct {
		name        string
		env         deliveries.APNSEnvironment
		counts      map[string]int64
		reasons     []deliveries.ReasonCount
		liveReasons []deliveries.ReasonCount
	}{
		{"production", prod,
			map[string]int64{key(alarm, ios, deliveries.StatusSubmitted): 1, key(update, ios, deliveries.StatusFailed): 1},
			[]deliveries.ReasonCount{{Reason: "BadDeviceToken", Count: 1}},
			[]deliveries.ReasonCount{{Reason: "BadDeviceToken", Count: 1}}},
		{"sandbox", sandbox,
			map[string]int64{key(alarm, ios, deliveries.StatusSubmitted): 1, key(update, ios, deliveries.StatusFailed): 1},
			[]deliveries.ReasonCount{{Reason: "TopicDisallowed", Count: 1}},
			[]deliveries.ReasonCount{{Reason: "TopicDisallowed", Count: 1}}},
		{"no environment", "",
			map[string]int64{
				key(alarm, ios, deliveries.StatusSubmitted): 2, key(update, ios, deliveries.StatusFailed): 2,
				key(alarm, ios, deliveries.StatusFailed): 1, key(alarm, android, deliveries.StatusFailed): 1,
			},
			nil, nil},
	} {
		in, err := repo.SummaryInputs(ctx, 1, base, base.Add(10*time.Minute), time.Hour, 8, tc.env)
		if err != nil {
			t.Fatalf("%s: SummaryInputs: %v", tc.name, err)
		}
		have := map[string]int64{}
		for _, c := range in.Counts {
			have[fmt.Sprintf("%d/%s/%s/%s", c.Bucket, c.Platform, c.Kind, c.Status)] += c.N
		}
		if !reflect.DeepEqual(have, tc.counts) {
			t.Errorf("%s: SummaryInputs.Counts = %v, want %v", tc.name, have, tc.counts)
		}
		if tc.env == "" {
			// Four distinct reasons tie at one each; their order is not
			// part of the contract, only that none is filtered out.
			if len(in.Reasons) != 4 || len(in.LiveReasons) != 2 {
				t.Errorf("%s: %d reasons and %d live reasons, want 4 and 2 (%+v / %+v)",
					tc.name, len(in.Reasons), len(in.LiveReasons), in.Reasons, in.LiveReasons)
			}
			continue
		}
		if !reflect.DeepEqual(in.Reasons, tc.reasons) {
			t.Errorf("%s: SummaryInputs.Reasons = %+v, want %+v", tc.name, in.Reasons, tc.reasons)
		}
		if !reflect.DeepEqual(in.LiveReasons, tc.liveReasons) {
			t.Errorf("%s: SummaryInputs.LiveReasons = %+v, want %+v", tc.name, in.LiveReasons, tc.liveReasons)
		}
	}
}
