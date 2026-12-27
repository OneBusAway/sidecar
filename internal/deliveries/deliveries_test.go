package deliveries_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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
		"a":                "",
		"":                 "",
		"é":                "",
		"éx":               "x",
		"xé":               "é",
		"aé":               "é",
		"日本語":              "語",
		"🙂":                "",
		"🙂🙃":               "🙃",
		"012345678é":       "2345678é",
		"日本語123456":        "本語123456",
		"\xff":             "",
		"\xff\xfe":         "\uFFFD",
		"0123456\xff89":    "23456\uFFFD89",
	} {
		got := deliveries.TokenSuffix(in)
		if !utf8.ValidString(got) {
			t.Errorf("TokenSuffix(%q) produced invalid UTF-8: % x", in, got)
		}
		if got != want {
			t.Errorf("TokenSuffix(%q) = %q, want %q", in, got, want)
		}
		if len(in) > 0 && got == in {
			t.Errorf("TokenSuffix(%q) returned whole token", in)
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

// fakeRepo applies what the Recorder's writer hands it to an in-memory
// table, optionally blocking or failing every write.
type fakeRepo struct {
	deliveries.Repository

	mu     sync.Mutex
	rows   []deliveries.Delivery
	calls  []string
	err    error
	block  chan struct{} // when set, Record waits on it
	pruned []int64       // PruneBatch results to hand back, in order
}

func (f *fakeRepo) Record(_ context.Context, ds []deliveries.Delivery, _ time.Time) error {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("record:%d", len(ds)))
	if f.err != nil {
		return f.err
	}
	f.rows = append(f.rows, ds...)
	return nil
}

func (f *fakeRepo) MarkByNotifID(_ context.Context, notifID string, status deliveries.Status, reason string, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "mark:"+notifID)
	for i := range f.rows {
		if f.rows[i].NotifID == notifID && f.rows[i].Status == deliveries.StatusSubmitted {
			f.rows[i].Status, f.rows[i].ErrorMessage = status, reason
			return true, f.err
		}
	}
	return false, f.err
}

func (f *fakeRepo) MarkAlertTokens(_ context.Context, pushID int64, outcomes []deliveries.TokenOutcome, _ time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("alert:%d:%d", pushID, len(outcomes)))
	return int64(len(outcomes)), f.err
}

func (f *fakeRepo) PruneBatch(_ context.Context, _ time.Time, limit int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("prune:%d", limit))
	if len(f.pruned) == 0 {
		return 0, f.err
	}
	n := f.pruned[0]
	f.pruned = f.pruned[1:]
	return n, f.err
}

func (f *fakeRepo) snapshot() ([]deliveries.Delivery, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]deliveries.Delivery(nil), f.rows...), append([]string(nil), f.calls...)
}

func newStarted(t *testing.T, repo deliveries.Repository, logger *slog.Logger, buffer int) *deliveries.Recorder {
	t.Helper()
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	r := deliveries.NewRecorderWithBuffer(repo, func() time.Time { return t0 }, logger, buffer)
	r.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		r.Close(ctx)
	})
	return r
}

// TestRecorderNeverBlocksASender: with the store wedged (every write
// blocks), recording returns at once; once the buffer is full further rows
// are dropped, counted and logged -- the sender never waits on SQLite.
func TestRecorderNeverBlocksASender(t *testing.T) {
	t.Parallel()
	repo := &fakeRepo{block: make(chan struct{})}
	var logged lockedBuilder
	r := newStarted(t, repo, slog.New(slog.NewTextHandler(&logged, nil)), 4)
	done := make(chan struct{})
	go func() {
		for range 100 {
			r.Record(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Record blocked behind a wedged store")
	}
	if r.Dropped() == 0 {
		t.Error("no rows dropped with the buffer full")
	}
	if !strings.Contains(logged.String(), "dropped") {
		t.Errorf("drops not logged: %q", logged.String())
	}
	close(repo.block)
}

// TestRecorderLogsStoreErrors: a store error is logged and swallowed; a nil
// Recorder is a no-op everywhere.
func TestRecorderLogsStoreErrors(t *testing.T) {
	t.Parallel()
	var nilRecorder *deliveries.Recorder
	nilRecorder.Record(deliveries.Delivery{RegionID: 1})
	nilRecorder.MarkFailed("x", "reason")
	nilRecorder.MarkAlertFailed(1, "tok", "reason")
	nilRecorder.Begin(deliveries.Delivery{Kind: deliveries.KindAlarm}).Finish(deliveries.StatusErrored, "x")
	nilRecorder.Flush()

	repo := &fakeRepo{err: errors.New("disk full")}
	var logged lockedBuilder
	r := newStarted(t, repo, slog.New(slog.NewTextHandler(&logged, nil)), 16)
	r.Record(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})
	r.Flush()
	if !strings.Contains(logged.String(), "disk full") {
		t.Errorf("store error not logged: %q", logged.String())
	}
}

// TestRecorderAppliesInEnqueueOrder: one writer applies every operation in
// the order it was enqueued, so a row recorded before its push went out is
// always in the table before the feedback that push provoked -- however
// fast gorush calls back.
func TestRecorderAppliesInEnqueueOrder(t *testing.T) {
	t.Parallel()
	repo := &fakeRepo{}
	r := newStarted(t, repo, nil, 64)
	a := r.Begin(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS})
	if !strings.HasPrefix(a.NotifID(), "delivery:alarm:") {
		t.Fatalf("NotifID = %q", a.NotifID())
	}
	r.MarkFailed(a.NotifID(), "Unregistered") // the feedback, before the send even returned
	a.Finish(deliveries.StatusSubmitted, "")
	r.Flush()
	rows, calls := repo.snapshot()
	if len(rows) != 1 || rows[0].Status != deliveries.StatusFailed || rows[0].ErrorMessage != "Unregistered" {
		t.Fatalf("rows = %+v, want the pre-recorded row flipped to failed", rows)
	}
	if calls[0] != "record:1" {
		t.Errorf("calls = %v, want the insert first", calls)
	}
	if rows[0].At.IsZero() {
		t.Error("row carries no enqueue instant")
	}

	// An errored send updates the pre-recorded row; a submitted one leaves it.
	b := r.Begin(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindLiveActivityUpdate, Platform: deliveries.PlatformIOS})
	b.Finish(deliveries.StatusErrored, "push: gorush request failed: timed out")
	r.Flush()
	if rows, _ = repo.snapshot(); rows[1].Status != deliveries.StatusErrored || rows[1].NotifID != b.NotifID() {
		t.Errorf("errored attempt = %+v", rows[1])
	}
}

// TestRecorderCloseDrains: rows buffered at shutdown are written before
// Close returns, and nothing is accepted afterwards.
func TestRecorderCloseDrains(t *testing.T) {
	t.Parallel()
	repo := &fakeRepo{}
	r := deliveries.NewRecorderWithBuffer(repo, func() time.Time { return t0 }, slog.New(slog.DiscardHandler), 64)
	r.Start()
	for range 10 {
		r.Record(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r.Close(ctx)
	if rows, _ := repo.snapshot(); len(rows) != 10 {
		t.Fatalf("rows after Close = %d, want 10", len(rows))
	}
	r.Record(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})
	if rows, _ := repo.snapshot(); len(rows) != 10 {
		t.Error("a row was accepted after Close")
	}
}

// TestRecorderPrunesInBatches: retention deletes in bounded batches until a
// short one, so no single statement holds the write lock for long.
func TestRecorderPrunesInBatches(t *testing.T) {
	t.Parallel()
	repo := &fakeRepo{pruned: []int64{deliveries.PruneBatchSize, deliveries.PruneBatchSize, 7}}
	r := deliveries.NewRecorder(repo, func() time.Time { return t0 }, slog.New(slog.DiscardHandler))
	r.Prune(context.Background())
	_, calls := repo.snapshot()
	want := fmt.Sprintf("prune:%d", deliveries.PruneBatchSize)
	if len(calls) != 3 || calls[0] != want || calls[2] != want {
		t.Fatalf("calls = %v, want three batches of %d", calls, deliveries.PruneBatchSize)
	}
}

// TestRecorderDropLogThrottle pins that drop warnings fire even near Unix
// epoch 0, respect the full 1-minute duration before repeating, and recover
// immediately if a non-monotonic clock steps backward.
func TestRecorderDropLogThrottle(t *testing.T) {
	t.Parallel()
	start := time.Unix(0, 500*int64(time.Millisecond)).UTC()
	now := start
	var logged lockedBuilder
	r := deliveries.NewRecorderWithBuffer(&fakeRepo{}, func() time.Time { return now }, slog.New(slog.NewTextHandler(&logged, nil)), 1)
	// Fill the 1-slot buffer (writer is not started), so every later Record drops.
	r.Record(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})

	steps := []struct {
		name      string
		at        time.Time
		wantCount int
	}{
		{"first drop near epoch zero logs", start, 1},
		{"sub-minute elapsed stays throttled", start.Add(59*time.Second + 999*time.Millisecond), 1},
		{"full interval logs again", start.Add(time.Minute), 2},
		{"backward clock jump recovers instead of stalling", start.Add(-10 * time.Minute), 3},
		{"same backward instant stays throttled", start.Add(-10 * time.Minute), 3},
	}
	for _, st := range steps {
		now = st.at
		r.Record(deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlarm})
		if got := strings.Count(logged.String(), "queue full"); got != st.wantCount {
			t.Fatalf("%s: log count = %d, want %d; logs=%q", st.name, got, st.wantCount, logged.String())
		}
	}
	if r.Dropped() != 5 {
		t.Errorf("Dropped = %d, want 5", r.Dropped())
	}
}

// lockedBuilder is a strings.Builder safe for the writer goroutine's logs.
type lockedBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuilder) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestBuildSummaryInvertedWindow(t *testing.T) {
	t.Parallel()
	// until preceding since across bucket boundaries used to produce a negative
	// slice length and panic in make([]Point, n).
	since := t0.Add(10 * time.Minute)
	until := t0
	counts := []deliveries.BucketCount{
		{Bucket: t0.Unix() / 300, Platform: deliveries.PlatformIOS, Kind: deliveries.KindAlarm, Status: deliveries.StatusSubmitted, N: 1},
	}
	got := deliveries.BuildSummary(counts, nil, nil, since, until, 5*time.Minute)
	if got.Throughput == nil || len(got.Throughput) != 0 {
		t.Errorf("Throughput = %#v, want empty non-nil slice", got.Throughput)
	}
	if got.PlatformSeries == nil || len(got.PlatformSeries) != 0 {
		t.Errorf("PlatformSeries = %#v, want empty map", got.PlatformSeries)
	}
	if got.KindSeries == nil || len(got.KindSeries) != 0 {
		t.Errorf("KindSeries = %#v, want empty map", got.KindSeries)
	}
}

func TestAPNSEnvironmentForGatewayDefault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		fallback deliveries.APNSEnvironment
		platform deliveries.Platform
		sandbox  bool
		want     deliveries.APNSEnvironment
	}{
		{"unspecified", "", deliveries.PlatformIOS, false, ""},
		{"production gateway", deliveries.APNSProduction, deliveries.PlatformIOS, false, deliveries.APNSProduction},
		{"sandbox gateway", deliveries.APNSSandbox, deliveries.PlatformIOS, false, deliveries.APNSSandbox},
		{"sandbox override", deliveries.APNSProduction, deliveries.PlatformIOS, true, deliveries.APNSSandbox},
		{"Android has no APNs route", deliveries.APNSProduction, deliveries.PlatformAndroid, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &deliveries.Recorder{DefaultAPNSEnvironment: tc.fallback}
			if got := r.APNSEnvironmentFor(tc.platform, tc.sandbox); got != tc.want {
				t.Errorf("APNs environment = %q, want %q", got, tc.want)
			}
		})
	}
}
