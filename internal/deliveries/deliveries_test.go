package deliveries_test

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
)

var t0 = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

func TestTokenSuffix(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"0123456789abcdef": "89abcdef",
		"123456789":        "23456789",
		"12345678":         "5678",
		"abc":              "c",
		"":                 "",
	} {
		if got := deliveries.TokenSuffix(in); got != want {
			t.Errorf("TokenSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTokenHashIsStableAndNotTheToken(t *testing.T) {
	t.Parallel()
	a, b := deliveries.TokenHash("tok"), deliveries.TokenHash("tok")
	if a != b || len(a) != 64 || strings.Contains(a, "tok") {
		t.Fatalf("TokenHash = %q / %q", a, b)
	}
	if deliveries.TokenHash("other") == a {
		t.Fatal("different tokens hash alike")
	}
}

func TestNewNotifID(t *testing.T) {
	t.Parallel()
	a, err := deliveries.NewNotifID(deliveries.KindAlarm)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := deliveries.NewNotifID(deliveries.KindAlarm)
	if a == b || !strings.HasPrefix(a, "delivery:alarm:") {
		t.Fatalf("NewNotifID = %q, %q; want distinct delivery:alarm: ids", a, b)
	}
}

func TestCleanReason(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 400)
	if got := deliveries.CleanReason(long); len(got) != deliveries.MaxErrorLen {
		t.Errorf("CleanReason(400 chars) length = %d, want %d", len(got), deliveries.MaxErrorLen)
	}
	if got := deliveries.CleanReason("  BadDeviceToken \n"); got != "BadDeviceToken" {
		t.Errorf("CleanReason = %q", got)
	}
}

// TestBuildSummary pins the console arithmetic against OBACloud's
// Dashboards::PushConsole: delivered = submitted, failed = failed + errored,
// zero-filled epoch-aligned buckets from since to until inclusive, kinds
// with no attempts omitted, platforms in iOS, Android, unknown order.
func TestBuildSummary(t *testing.T) {
	t.Parallel()
	since, until := t0, t0.Add(15*time.Minute)
	step := 5 * time.Minute
	bucket := func(at time.Time) int64 { return at.Unix() / int64(step.Seconds()) }
	counts := []deliveries.BucketCount{
		{Bucket: bucket(t0), Platform: "ios", Kind: deliveries.KindAlarm, Status: deliveries.StatusSubmitted, N: 3},
		{Bucket: bucket(t0), Platform: "android", Kind: deliveries.KindAlarm, Status: deliveries.StatusFailed, N: 1},
		{Bucket: bucket(t0.Add(10 * time.Minute)), Platform: "ios", Kind: deliveries.KindLiveActivityUpdate, Status: deliveries.StatusErrored, N: 2},
		{Bucket: bucket(t0.Add(10 * time.Minute)), Platform: "ios", Kind: deliveries.KindAlert, Status: deliveries.StatusSubmitted, N: 4},
	}
	reasons := []deliveries.ReasonCount{{Reason: "BadDeviceToken", Count: 3}}
	laReasons := []deliveries.ReasonCount{{Reason: "errored", Count: 2}}
	got := deliveries.BuildSummary(counts, reasons, laReasons, since, until, step)

	if o := got.Overview; o.Delivered != 7 || o.Failed != 3 || o.Attempts != 10 || o.SuccessRate == nil || *o.SuccessRate != 0.7 {
		t.Errorf("overview = %+v", got.Overview)
	}
	wantPlatforms := []deliveries.PlatformTotal{
		{Platform: "ios", Delivered: 7, Failed: 2},
		{Platform: "android", Delivered: 0, Failed: 1},
	}
	if !reflect.DeepEqual(got.Platforms, wantPlatforms) {
		t.Errorf("platforms = %+v, want %+v", got.Platforms, wantPlatforms)
	}
	wantKinds := []deliveries.KindTotal{
		{Kind: deliveries.KindAlarm, Delivered: 3, Failed: 1},
		{Kind: deliveries.KindLiveActivityUpdate, Delivered: 0, Failed: 2},
		{Kind: deliveries.KindAlert, Delivered: 4, Failed: 0},
	}
	if !reflect.DeepEqual(got.Kinds, wantKinds) {
		t.Errorf("kinds = %+v, want %+v", got.Kinds, wantKinds)
	}
	wantThroughput := []deliveries.Point{
		{T: t0, Count: 4, Delivered: 3, Failed: 1},
		{T: t0.Add(5 * time.Minute)},
		{T: t0.Add(10 * time.Minute), Count: 6, Delivered: 4, Failed: 2},
		{T: t0.Add(15 * time.Minute)},
	}
	if !reflect.DeepEqual(got.Throughput, wantThroughput) {
		t.Errorf("throughput = %+v, want %+v", got.Throughput, wantThroughput)
	}
	if len(got.PlatformSeries) != 2 || len(got.PlatformSeries["ios"]) != 4 ||
		got.PlatformSeries["ios"][0].Count != 3 || got.PlatformSeries["ios"][2].Count != 6 ||
		got.PlatformSeries["android"][0].Count != 1 || got.PlatformSeries["android"][2].Count != 0 {
		t.Errorf("platform_series = %+v", got.PlatformSeries)
	}
	if len(got.KindSeries) != 3 || got.KindSeries[deliveries.KindAlert][2].Count != 4 || got.KindSeries[deliveries.KindAlarm][0].Count != 4 {
		t.Errorf("kind_series = %+v", got.KindSeries)
	}
	if !reflect.DeepEqual(got.TopFailureReasons, reasons) || !reflect.DeepEqual(got.LiveActivityFailureReasons, laReasons) {
		t.Errorf("reasons = %+v / %+v", got.TopFailureReasons, got.LiveActivityFailureReasons)
	}
}

func TestBuildSummaryEmpty(t *testing.T) {
	t.Parallel()
	got := deliveries.BuildSummary(nil, nil, nil, t0, t0.Add(time.Hour), time.Hour)
	if got.Overview.SuccessRate != nil || got.Overview.Attempts != 0 {
		t.Errorf("overview = %+v, want zero with null success rate", got.Overview)
	}
	if got.Platforms == nil || got.Kinds == nil || got.PlatformSeries == nil || got.KindSeries == nil ||
		got.TopFailureReasons == nil || got.LiveActivityFailureReasons == nil {
		t.Errorf("empty summary has nil collections: %+v", got)
	}
	if len(got.Throughput) != 2 {
		t.Errorf("throughput = %+v, want two zero buckets", got.Throughput)
	}
}

// fakeRepo records what the Recorder hands it, failing on demand.
type fakeRepo struct {
	deliveries.Repository
	recorded []deliveries.Delivery
	marked   []string
	err      error
	// ctxErr and hadDeadline describe the context Record ran on, read at
	// call time (it is cancelled once Record returns).
	ctxErr      error
	hadDeadline bool
}

func (f *fakeRepo) Record(ctx context.Context, ds []deliveries.Delivery, _ time.Time) error {
	f.ctxErr = ctx.Err()
	_, f.hadDeadline = ctx.Deadline()
	if f.err != nil {
		return f.err
	}
	f.recorded = append(f.recorded, ds...)
	return nil
}

func (f *fakeRepo) MarkFailedByNotifID(_ context.Context, notifID, reason string, _ time.Time) (bool, error) {
	f.marked = append(f.marked, notifID+"="+reason)
	return true, f.err
}

func (f *fakeRepo) MarkFailedByAlertToken(_ context.Context, pushID int64, hash, reason string, _ time.Time) (bool, error) {
	f.marked = append(f.marked, "alert="+reason)
	return true, f.err
}

// TestRecorderNeverFails: a store error is logged and swallowed; a nil
// Recorder is a no-op; a cancelled caller context still records (the send
// already happened), under the Recorder's own deadline.
func TestRecorderNeverFails(t *testing.T) {
	t.Parallel()
	var nilRecorder *deliveries.Recorder
	nilRecorder.Record(context.Background(), deliveries.Delivery{RegionID: 1})
	nilRecorder.MarkFailed(context.Background(), "x", "reason")
	nilRecorder.MarkAlertFailed(context.Background(), 1, "tok", "reason")

	repo := &fakeRepo{err: errors.New("disk full")}
	var logged strings.Builder
	r := deliveries.NewRecorder(repo, func() time.Time { return t0 }, slog.New(slog.NewTextHandler(&logged, nil)))
	r.Record(context.Background(), deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})
	if !strings.Contains(logged.String(), "disk full") {
		t.Errorf("store error not logged: %q", logged.String())
	}

	repo.err = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Record(ctx, deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})
	if len(repo.recorded) != 1 {
		t.Fatalf("recorded = %d rows after a cancelled caller context, want 1", len(repo.recorded))
	}
	if repo.ctxErr != nil {
		t.Errorf("Record ran on the caller's cancelled context: %v", repo.ctxErr)
	}
	if !repo.hadDeadline {
		t.Error("Record has no deadline of its own")
	}
}

// TestRecorderMarkFailed: a notif_id flips its own row; an alert bounce
// flips by push and token hash; a blank notif_id or token is skipped.
func TestRecorderMarkFailed(t *testing.T) {
	t.Parallel()
	repo := &fakeRepo{}
	r := deliveries.NewRecorder(repo, func() time.Time { return t0 }, slog.New(slog.DiscardHandler))
	r.MarkAlertFailed(context.Background(), 7, "tok", "BadDeviceToken")
	r.MarkFailed(context.Background(), "delivery:alarm:abc", "Unregistered")
	r.MarkFailed(context.Background(), "", "Unregistered")
	r.MarkAlertFailed(context.Background(), 7, "", "Unregistered")
	if want := []string{"alert=BadDeviceToken", "delivery:alarm:abc=Unregistered"}; !reflect.DeepEqual(repo.marked, want) {
		t.Errorf("marked = %v, want %v", repo.marked, want)
	}
}
