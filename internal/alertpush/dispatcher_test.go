package alertpush_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/push"
	"github.com/OneBusAway/sidecar/internal/pushreg"
)

// fakeSender records every batch. failOn returns an error for the nth call
// (1-based) when non-zero; rejectTokens are reported as inline rejections.
type fakeSender struct {
	mu           sync.Mutex
	calls        []sentBatch
	failOn       int
	rejectTokens map[string]string
}

type sentBatch struct {
	notifID string
	n       push.Notification
}

func (s *fakeSender) SendBatch(_ context.Context, n push.Notification, notifID string) (push.BatchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, sentBatch{notifID: notifID, n: n})
	if s.failOn == len(s.calls) {
		return push.BatchResult{}, errors.New("gorush: 502")
	}
	var res push.BatchResult
	for _, tok := range n.Tokens {
		if reason, ok := s.rejectTokens[tok]; ok {
			res.Rejected = append(res.Rejected, push.Rejection{Token: tok, Reason: reason})
		}
	}
	return res, nil
}

// cancelingSender cancels the push out from under the dispatcher on its
// first batch, standing in for an operator hitting cancel mid-send.
type cancelingSender struct {
	t      *testing.T
	repo   alertpush.Repository
	pushID int64
	calls  int
}

func (s *cancelingSender) SendBatch(ctx context.Context, _ push.Notification, _ string) (push.BatchResult, error) {
	s.calls++
	if s.calls == 1 {
		if err := s.repo.Cancel(ctx, s.pushID, base); err != nil {
			s.t.Errorf("cancel mid-send: %v", err)
		}
	}
	return push.BatchResult{}, nil
}

type alwaysFail struct{}

func (alwaysFail) SendBatch(context.Context, push.Notification, string) (push.BatchResult, error) {
	return push.BatchResult{}, errors.New("down")
}

func newDispatcher(f fixture, sender push.BatchSender, now *time.Time) *alertpush.Dispatcher {
	return &alertpush.Dispatcher{
		Repo: f.store.AlertPushes(), Alerts: f.store.Alerts(), PushRegs: f.store.PushRegs(),
		Sender: sender, Now: func() time.Time { return *now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func (f fixture) registerFull(t *testing.T, token, os, locale string, sandbox, test bool) {
	t.Helper()
	up := pushreg.Upsert{RegionID: 1, Token: token, OperatingSystem: os, APNSSandbox: sandbox, Locale: ptr(locale)}
	if test {
		up.TestDevice, up.Description = ptr(true), ptr("QA")
	}
	if err := f.store.PushRegs().Upsert(context.Background(), up, base); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) translate(t *testing.T, a alerts.Alert, lang string, field alerts.Field, text string) {
	t.Helper()
	src := a.HeaderText
	if field == alerts.FieldDescription {
		src = a.DescriptionText
	}
	if err := f.store.Alerts().UpsertTranslation(context.Background(), a.ID, alerts.Translation{
		Language: lang, Field: field, Text: text, SourceSHA256: alerts.SourceHash(src)}, base); err != nil {
		t.Fatal(err)
	}
}

func TestDispatcherGroupsByPlatformLocaleAndSandbox(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.translate(t, a, "es", alerts.FieldHeader, "Título")
	f.translate(t, a, "zh-Hant", alerts.FieldHeader, "改道")
	f.registerFull(t, "ios-zh-hant-tw", pushreg.OSIOS, "zh-Hant-TW", false, false)
	f.registerFull(t, "ios-en-prod", pushreg.OSIOS, "en-US", false, false)
	f.registerFull(t, "ios-en-sandbox", pushreg.OSIOS, "", true, false)
	f.registerFull(t, "ios-es-mx", pushreg.OSIOS, "es-MX", false, false) // bare-subtag match → es
	f.registerFull(t, "android-es", pushreg.OSAndroid, "es", false, false)
	f.registerFull(t, "android-de", pushreg.OSAndroid, "de", false, false) // no catalog match → English
	// Registration writes apns_sandbox for every platform, so an Android row
	// can carry true; it must not split the FCM batch (design spec §2.6).
	f.registerFull(t, "android-de-sandbox", pushreg.OSAndroid, "de", true, false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}

	sender := &fakeSender{}
	now := base.Add(time.Second)
	d := newDispatcher(f, sender, &now)
	d.RunOnce(context.Background())

	// Expect exactly six groups; the order of the groups within a page is
	// not contractual, so match by content. Token order within a group is:
	// ListAudience pages ascending by registration id.
	type key struct {
		platform push.Platform
		sandbox  bool
		title    string
		body     string
	}
	got := map[key][]string{}
	for _, c := range sender.calls {
		if c.notifID != alertpush.NotifID(p.ID) {
			t.Errorf("notif_id = %q, want %q", c.notifID, alertpush.NotifID(p.ID))
		}
		// The fan-out carries copy only; the structured payload is the
		// alarm/Live Activity path, not this one.
		if c.n.Data != nil {
			t.Errorf("Data = %v, want nil", c.n.Data)
		}
		got[key{c.n.Platform, c.n.Sandbox, c.n.Title, c.n.Message}] = c.n.Tokens
	}
	// Only the header is translated, so every group's body is the alert's
	// English description.
	want := map[key][]string{
		{push.PlatformIOS, false, "改道", "Desc"}:         {"ios-zh-hant-tw"},
		{push.PlatformIOS, false, "Hdr", "Desc"}:        {"ios-en-prod"},
		{push.PlatformIOS, true, "Hdr", "Desc"}:         {"ios-en-sandbox"},
		{push.PlatformIOS, false, "Título", "Desc"}:     {"ios-es-mx"},
		{push.PlatformAndroid, false, "Título", "Desc"}: {"android-es"},
		{push.PlatformAndroid, false, "Hdr", "Desc"}:    {"android-de", "android-de-sandbox"},
	}
	if len(got) != len(want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
	for k, toks := range want {
		if !slices.Equal(got[k], toks) {
			t.Errorf("group %+v tokens = %v, want %v", k, got[k], toks)
		}
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusSent || final.DeviceCount != 7 || final.SubmittedCount != 7 || final.FailedCount != 0 {
		t.Errorf("final push = %+v", final)
	}
	if final.CompletedAt == nil || !final.CompletedAt.Equal(now) {
		t.Errorf("CompletedAt = %v, want %v", final.CompletedAt, now)
	}
}

func TestDispatcherResumesFromCursorAfterTransportError(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	// Exercise paging with one page of BatchSize plus a short remainder:
	// every registration shares a group, so page N is exactly one batch.
	for i := 0; i < alertpush.BatchSize+3; i++ {
		f.registerFull(t, "tok-"+strconv.Itoa(i), pushreg.OSAndroid, "", false, false)
	}
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{failOn: 2} // page 1 succeeds, page 2's (only) group fails
	now := base
	d := newDispatcher(f, sender, &now)
	d.RunOnce(context.Background())

	mid, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if mid.Status != alertpush.StatusSending || mid.Attempts != 1 || mid.LastError != "gorush: 502" {
		t.Fatalf("after failure: %+v", mid)
	}
	if mid.SubmittedCount != alertpush.BatchSize || mid.BatchCursor == 0 {
		t.Fatalf("page 1 not committed: submitted %d cursor %d", mid.SubmittedCount, mid.BatchCursor)
	}

	// Not yet stuck: a cycle 1 minute later leaves it alone.
	now = base.Add(time.Minute)
	d.RunOnce(context.Background())
	if len(sender.calls) != 2 {
		t.Fatalf("calls after non-stuck cycle = %d, want 2", len(sender.calls))
	}

	// Stuck: reclaimed, resumes at the cursor and sends ONLY the last page.
	now = base.Add(alertpush.StuckAfter + time.Minute)
	d.RunOnce(context.Background())
	if len(sender.calls) != 3 {
		t.Fatalf("calls after reclaim = %d, want 3", len(sender.calls))
	}
	if got := len(sender.calls[2].n.Tokens); got != 3 {
		t.Errorf("resumed page size = %d, want 3 (the remainder, not the whole audience)", got)
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusSent || final.SubmittedCount != int64(alertpush.BatchSize+3) {
		t.Errorf("final = %+v", final)
	}
	if final.Attempts != 0 || final.LastError != "" {
		t.Errorf("a committed page must clear the streak: attempts %d last_error %q", final.Attempts, final.LastError)
	}
}

func TestDispatcherMarksFailedAfterMaxAttempts(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok", false)
	p, _ := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	now := base
	d := newDispatcher(f, &alwaysFail{}, &now)
	for i := 0; i < alertpush.MaxAttempts; i++ {
		d.RunOnce(context.Background())
		now = now.Add(alertpush.StuckAfter + time.Minute)
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusFailed || final.Attempts != alertpush.MaxAttempts || final.CompletedAt == nil {
		t.Errorf("final = %+v", final)
	}
}

func TestDispatcherCountsInlineRejections(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "good", false)
	f.register(t, "bad", false)
	p, _ := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	now := base
	d := newDispatcher(f, &fakeSender{rejectTokens: map[string]string{"bad": "BadDeviceToken"}}, &now)
	d.RunOnce(context.Background())
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.SubmittedCount != 1 || final.FailedCount != 1 || final.Status != alertpush.StatusSent {
		t.Errorf("final = %+v", final)
	}
	if len(final.FailureReasons) != 1 || final.FailureReasons[0] != (alertpush.FailureReason{Reason: "BadDeviceToken", Count: 1}) {
		t.Errorf("FailureReasons = %v", final.FailureReasons)
	}
}

func TestDispatcherSanitizesInlineRejectionReasons(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok-ctrl", false)
	f.register(t, "tok-long", false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	ctrlRaw := "\t \x1b[31mBad\n\x00Token\r  "
	longRaw := strings.Repeat("é", alertpush.MaxFailureReasonRunes+15)
	now := base
	d := newDispatcher(f, &fakeSender{rejectTokens: map[string]string{
		"tok-ctrl": ctrlRaw,
		"tok-long": longRaw,
	}}, &now)
	d.RunOnce(context.Background())

	final, getErr := f.store.AlertPushes().Get(context.Background(), p.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	want := []alertpush.FailureReason{
		{Reason: "[31mBadToken", Count: 1},
		{Reason: strings.Repeat("é", alertpush.MaxFailureReasonRunes), Count: 1},
	}
	if !slices.Equal(final.FailureReasons, want) {
		t.Errorf("FailureReasons = %+v, want %+v", final.FailureReasons, want)
	}
}

func TestDispatcherCanceledPushIsNotSent(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok", false)
	p, _ := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err := f.store.AlertPushes().Cancel(context.Background(), p.ID, base); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	now := base
	newDispatcher(f, sender, &now).RunOnce(context.Background())
	if len(sender.calls) != 0 {
		t.Errorf("calls = %d, want 0 for a canceled push", len(sender.calls))
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusCanceled {
		t.Errorf("Status = %s, want canceled (Claim must not resurrect it)", final.Status)
	}
}

func TestDispatcherCancelMidSendYieldsWithoutCommittingPage(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	// Two pages: if the yield does not fire, the dispatcher walks on to the
	// second one and the batch count gives it away.
	for i := 0; i < alertpush.BatchSize+3; i++ {
		f.registerFull(t, "tok-"+strconv.Itoa(i), pushreg.OSAndroid, "", false, false)
	}
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	sender := &cancelingSender{t: t, repo: f.store.AlertPushes(), pushID: p.ID}
	now := base
	newDispatcher(f, sender, &now).RunOnce(context.Background())

	if sender.calls != 1 {
		t.Errorf("batches = %d, want 1 (AdvanceCursor must report the cancel and stop the send)", sender.calls)
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusCanceled {
		t.Errorf("Status = %s, want canceled (the dispatcher must not overwrite the operator's cancel)", final.Status)
	}
	// The row stopped being ours the moment it left sending, so the
	// in-flight page's progress is deliberately dropped (design spec §2.6).
	if final.SubmittedCount != 0 || final.BatchCursor != 0 {
		t.Errorf("uncommitted page leaked: submitted %d cursor %d, want 0 and 0", final.SubmittedCount, final.BatchCursor)
	}
}

func TestDispatcherTestAudienceReachesOnlyTestDevices(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "qa", true)
	f.register(t, "rider", false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceTest, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	now := base
	newDispatcher(f, sender, &now).RunOnce(context.Background())

	if len(sender.calls) != 1 {
		t.Fatalf("batches = %d, want 1", len(sender.calls))
	}
	if got := sender.calls[0].n.Tokens; !slices.Equal(got, []string{"qa"}) {
		t.Errorf("tokens = %v, want only the test device", got)
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusSent || final.DeviceCount != 1 || final.SubmittedCount != 1 {
		t.Errorf("final = %+v, want sent with a 1-device test audience", final)
	}
}

func TestDispatcherUnpublishedAlertCancelsPush(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok", false)
	p, _ := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err := f.store.Alerts().SetPublished(context.Background(), a.ID, false, base); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	now := base
	newDispatcher(f, sender, &now).RunOnce(context.Background())
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusCanceled || len(sender.calls) != 0 || final.LastError == "" {
		t.Errorf("final = %+v, calls %d", final, len(sender.calls))
	}
}

func TestDispatcherNoSenderFailsPush(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok", false)
	p, _ := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	now := base
	newDispatcher(f, nil, &now).RunOnce(context.Background())
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusFailed {
		t.Errorf("Status = %s, want failed", final.Status)
	}
	// Operators read this string in the SPA; it must name both knobs.
	const want = "no push transport configured (--gorush-url/SIDECAR_GORUSH_URL)"
	if final.LastError != want {
		t.Errorf("LastError = %q, want %q", final.LastError, want)
	}
}

// TestDispatcherWakeSignalsWakeC pins the dispatcher's side of the wake
// contract: Wake makes WakeC readable, never blocks, and coalesces --
// repeated Wakes before the runner reads yield one signal. That a signal
// on Loop.Wake produces a RunOnce is lease.Runner's contract, pinned in
// its own tests.
func TestDispatcherWakeSignalsWakeC(t *testing.T) {
	d := &alertpush.Dispatcher{}
	d.Wake()
	d.Wake()
	d.Wake()
	select {
	case <-d.WakeC():
	default:
		t.Fatal("WakeC not readable after Wake")
	}
	select {
	case <-d.WakeC():
		t.Fatal("second signal readable; want repeated Wakes coalesced into one")
	default:
	}
}

// failingSender always errors and counts its calls, standing in for a
// transport that is down for the whole test.
type failingSender struct{ calls int }

func (s *failingSender) SendBatch(context.Context, push.Notification, string) (push.BatchResult, error) {
	s.calls++
	return push.BatchResult{}, errors.New("down")
}

func TestDispatcherFirstCycleAdoptsOrphanedSends(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok", false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}

	// A process that claimed the push and then died leaves the row `sending`
	// with a fresh updated_at -- exactly what a SIGTERM mid-cycle produces.
	crashed := &failingSender{}
	now := base
	d1 := newDispatcher(f, crashed, &now)
	d1.RunOnce(context.Background())
	orphan, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if orphan.Status != alertpush.StatusSending || !orphan.UpdatedAt.Equal(now) {
		t.Fatalf("orphan = status %s updated %v, want sending at %v", orphan.Status, orphan.UpdatedAt, now)
	}

	// A second cycle of the SAME dispatcher must not re-adopt: adoption is
	// first-cycle-only, and this row is not yet stuck.
	d1.RunOnce(context.Background())
	if crashed.calls != 1 {
		t.Errorf("sends by the same dispatcher = %d, want 1 (a fresh sending row is not re-adopted)", crashed.calls)
	}

	// The restarted process adopts it at once -- no StuckAfter wait, and the
	// clock has not moved.
	sender := &fakeSender{}
	d2 := newDispatcher(f, sender, &now)
	d2.RunOnce(context.Background())
	if len(sender.calls) != 1 {
		t.Fatalf("sends after restart = %d, want 1 (first cycle adopts every sending row)", len(sender.calls))
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusSent || final.SubmittedCount != 1 {
		t.Errorf("final = %+v, want sent with 1 submitted", final)
	}
}

// claimFailOnceRepo fails the first Claim call and delegates subsequent calls,
// standing in for a transient store lock or cancelled context at startup.
type claimFailOnceRepo struct {
	alertpush.Repository
	failed bool
	err    error
}

func (r *claimFailOnceRepo) Claim(ctx context.Context, now, stuckBefore time.Time) ([]alertpush.Push, error) {
	if !r.failed {
		r.failed = true
		return nil, r.err
	}
	return r.Repository.Claim(ctx, now, stuckBefore)
}

func TestDispatcherBootAdoptionSurvivesClaimFailure(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok", false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}

	// Previous process claimed the push and died mid-send with a fresh updated_at.
	crashed := &failingSender{}
	now := base
	d1 := newDispatcher(f, crashed, &now)
	d1.RunOnce(context.Background())

	// Restarted dispatcher's first Claim fails (e.g. transient store error).
	// Boot adoption must stay armed for the next Claim instead of falling back
	// to StuckAfter. failOn: 1 also forces the recovered adoption cycle to leave
	// the row sending so we can verify adoption is consumed once Claim succeeds.
	sender := &fakeSender{failOn: 1}
	d2 := newDispatcher(f, sender, &now)
	d2.Repo = &claimFailOnceRepo{Repository: f.store.AlertPushes(), err: errors.New("database is locked")}

	d2.RunOnce(context.Background())
	if len(sender.calls) != 0 {
		t.Fatalf("sends after failed Claim = %d, want 0", len(sender.calls))
	}

	// Next cycle recovers without StuckAfter advancing and adopts the orphan.
	d2.RunOnce(context.Background())
	if len(sender.calls) != 1 {
		t.Fatalf("sends after recovered Claim = %d, want 1 (adoption preserved across failed Claim)", len(sender.calls))
	}

	// Once Claim has succeeded, a third cycle does not re-adopt fresh sending rows.
	d2.RunOnce(context.Background())
	if len(sender.calls) != 1 {
		t.Errorf("sends on subsequent cycle = %d, want 1 (adoption consumed after successful Claim)", len(sender.calls))
	}

	// Once StuckAfter elapses, normal reclaim finishes the push.
	now = now.Add(alertpush.StuckAfter + time.Minute)
	d2.RunOnce(context.Background())
	if len(sender.calls) != 2 {
		t.Fatalf("sends after StuckAfter = %d, want 2", len(sender.calls))
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusSent || final.SubmittedCount != 1 {
		t.Errorf("final = %+v, want sent with 1 submitted", final)
	}
}

// cursorFailRepo is a real repository whose cursor commit always fails,
// standing in for a store that has gone read-only mid-send.
type cursorFailRepo struct {
	alertpush.Repository
	err error
}

func (r cursorFailRepo) AdvanceCursor(context.Context, int64, int64, int64, int64, time.Time) (bool, error) {
	return false, r.err
}

func TestDispatcherCursorWriteFailureCountsAsAttempt(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok", false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	now := base
	d := newDispatcher(f, sender, &now)
	d.Repo = cursorFailRepo{Repository: f.store.AlertPushes(), err: errors.New("disk full")}

	d.RunOnce(context.Background())
	mid, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if mid.Attempts != 1 || mid.Status != alertpush.StatusSending {
		t.Fatalf("after a failed cursor commit: attempts %d status %s, want 1 and sending", mid.Attempts, mid.Status)
	}
	if mid.LastError != "disk full" {
		t.Errorf("LastError = %q, want the store error verbatim", mid.LastError)
	}

	// Without the attempt count this page would be re-sent on every reclaim
	// forever; MaxAttempts bounds the duplicates instead.
	for i := 1; i < alertpush.MaxAttempts; i++ {
		now = now.Add(alertpush.StuckAfter + time.Minute)
		d.RunOnce(context.Background())
	}
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	if final.Status != alertpush.StatusFailed || final.Attempts != alertpush.MaxAttempts {
		t.Errorf("final = status %s attempts %d, want failed and %d", final.Status, final.Attempts, alertpush.MaxAttempts)
	}
	if len(sender.calls) != alertpush.MaxAttempts {
		t.Errorf("batches = %d, want %d (one duplicate per attempt, then no more)", len(sender.calls), alertpush.MaxAttempts)
	}
}

// TestDispatcherRecordsDeliveries: one row per device per batch -- submitted
// for an accepted token, failed with the inline reason for a rejected one,
// errored with the transport error for every token in a batch that never
// reached gorush -- each linked to its push, carrying the token's suffix and
// hash (the feedback key) but no notif_id, which the batch shares.
func TestDispatcherRecordsDeliveries(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.registerFull(t, "ios-token-good-0001", pushreg.OSIOS, "en", false, false)
	f.registerFull(t, "ios-token-bad-00002", pushreg.OSIOS, "en", false, false)
	f.registerFull(t, "android-token-00003", pushreg.OSAndroid, "en", false, false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	now := base
	// iOS goes first (registration order); its batch succeeds with one
	// rejection, Android's batch fails in transport.
	sender := &fakeSender{rejectTokens: map[string]string{"ios-token-bad-00002": "BadDeviceToken"}, failOn: 2}
	d := newDispatcher(f, sender, &now)
	d.Deliveries = deliveries.NewRecorder(f.store.Deliveries(), func() time.Time { return now }, nil)
	d.Deliveries.Start()
	d.RunOnce(context.Background())
	d.Deliveries.Flush()

	rows, _, err := f.store.Deliveries().ListWithCount(context.Background(), deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	bySuffix := map[string]deliveries.Row{}
	for _, r := range rows {
		bySuffix[r.TokenSuffix] = r
		if r.Kind != deliveries.KindAlert || r.AlertPushID == nil || *r.AlertPushID != p.ID || r.NotifID != "" {
			t.Errorf("row = %+v, want an alert row of push %d with no notif_id", r, p.ID)
		}
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3: %+v", len(rows), rows)
	}
	for suffix, want := range map[string]struct {
		token    string
		platform deliveries.Platform
		status   deliveries.Status
		msg      string
	}{
		"ood-0001": {"ios-token-good-0001", deliveries.PlatformIOS, deliveries.StatusSubmitted, ""},
		"ad-00002": {"ios-token-bad-00002", deliveries.PlatformIOS, deliveries.StatusFailed, "BadDeviceToken"},
		"en-00003": {"android-token-00003", deliveries.PlatformAndroid, deliveries.StatusErrored, "gorush: 502"},
	} {
		r, ok := bySuffix[suffix]
		if !ok {
			t.Errorf("no row with suffix %q", suffix)
			continue
		}
		if r.Platform != want.platform || r.Status != want.status || r.ErrorMessage != want.msg || r.TokenHash != deliveries.TokenHash(want.token) {
			t.Errorf("row %s = %+v, want %+v", suffix, r, want)
		}
	}
}

// TestBatchOutcomes pins what a batch's gorush answer means per token,
// including rejections whose token gorush masked (log.hide_token): each
// still fails one otherwise-accepted token, so the delivery rows agree with
// the push's submitted_count.
func TestBatchOutcomes(t *testing.T) {
	tokens := []string{"tok-a", "tok-b", "tok-c", "tok-d"}
	failed := func(outs []deliveries.TokenOutcome) map[string]string {
		got := map[string]string{}
		for _, o := range outs {
			got[o.Hash] = string(o.Status) + ":" + o.Reason
		}
		return got
	}
	h := deliveries.TokenHash
	if got := failed(alertpush.BatchOutcomes(tokens, push.BatchResult{}, nil)); len(got) != 0 {
		t.Errorf("accepted batch outcomes = %v, want none", got)
	}
	if got := failed(alertpush.BatchOutcomes(tokens, push.BatchResult{}, errors.New("gorush: 502"))); len(got) != 4 || got[h("tok-c")] != "errored:gorush: 502" {
		t.Errorf("failed request outcomes = %v, want every token errored", got)
	}
	res := push.BatchResult{Rejected: []push.Rejection{
		{Token: "tok-c", Reason: "BadDeviceToken"},
		{Token: "tok-*******-x", Reason: "Unregistered"},
		{Token: "**********", Reason: "Unregistered"},
	}}
	got := failed(alertpush.BatchOutcomes(tokens, res, nil))
	want := map[string]string{
		h("tok-c"): "failed:BadDeviceToken",
		h("tok-a"): "failed:Unregistered", // masked: first otherwise-accepted token
		h("tok-b"): "failed:Unregistered", // masked: the next one
	}
	if len(got) != len(want) {
		t.Fatalf("outcomes = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("outcome %s = %q, want %q", k, got[k], v)
		}
	}
}

// TestDispatcherMaskedRejectionsStillCount: with gorush masking tokens, the
// recorded rows' failures equal the push's own failure accounting.
func TestDispatcherMaskedRejectionsStillCount(t *testing.T) {
	f := newFixture(t)
	a := f.alert(t, true, false)
	f.register(t, "tok-one", false)
	f.register(t, "tok-two", false)
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	now := base
	d := newDispatcher(f, &maskingSender{}, &now)
	d.Deliveries = deliveries.NewRecorder(f.store.Deliveries(), func() time.Time { return now }, nil)
	d.Deliveries.Start()
	d.RunOnce(context.Background())
	d.Deliveries.Flush()
	final, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
	_, failedRows, err := f.store.Deliveries().ListWithCount(context.Background(), deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusFailed)}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, submittedRows, _ := f.store.Deliveries().ListWithCount(context.Background(), deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusSubmitted)}, 1, 0)
	if final.SubmittedCount != 1 || final.FailedCount != 1 || submittedRows != final.SubmittedCount || failedRows != final.FailedCount {
		t.Errorf("push submitted=%d failed=%d; rows submitted=%d failed=%d -- want them to agree (1/1)",
			final.SubmittedCount, final.FailedCount, submittedRows, failedRows)
	}
}

// maskingSender rejects one token per batch, reporting it masked the way
// gorush's log.hide_token does.
type maskingSender struct{}

func (maskingSender) SendBatch(_ context.Context, n push.Notification, _ string) (push.BatchResult, error) {
	return push.BatchResult{Rejected: []push.Rejection{{Token: "**********" + n.Tokens[0][len(n.Tokens[0])-2:], Reason: "BadDeviceToken"}}}, nil
}

// attemptSpyRepo wraps Repository to count RecordAttempt calls and optionally
// inject an AdvanceCursor error.
type attemptSpyRepo struct {
	alertpush.Repository
	attemptCalls int
	advErr       error
}

func (r *attemptSpyRepo) RecordAttempt(ctx context.Context, id int64, errMsg string, now time.Time) (int64, error) {
	r.attemptCalls++
	return r.Repository.RecordAttempt(ctx, id, errMsg, now)
}

func (r *attemptSpyRepo) AdvanceCursor(ctx context.Context, id, prevCursor, newCursor, submitted int64, now time.Time) (bool, error) {
	if r.advErr != nil {
		return false, r.advErr
	}
	return r.Repository.AdvanceCursor(ctx, id, prevCursor, newCursor, submitted, now)
}

type funcBatchSender struct {
	fn func(ctx context.Context, n push.Notification, notifID string) (push.BatchResult, error)
}

func (s funcBatchSender) SendBatch(ctx context.Context, n push.Notification, notifID string) (push.BatchResult, error) {
	return s.fn(ctx, n, notifID)
}

func TestDispatcherCancellationSkipsRecordAttempt(t *testing.T) {
	t.Run("SendBatch canceled skips RecordAttempt", func(t *testing.T) {
		f := newFixture(t)
		a := f.alert(t, true, false)
		f.register(t, "tok", false)
		p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		sigterm := errors.New("terminated signal received")
		now := base
		spy := &attemptSpyRepo{Repository: f.store.AlertPushes()}
		d := newDispatcher(f, funcBatchSender{fn: func(context.Context, push.Notification, string) (push.BatchResult, error) {
			cancel(sigterm)
			return push.BatchResult{}, fmt.Errorf("push: %w", sigterm)
		}}, &now)
		d.Repo = spy

		d.RunOnce(ctx)

		if spy.attemptCalls != 0 {
			t.Errorf("RecordAttempt calls = %d, want 0", spy.attemptCalls)
		}
		got, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
		if got.Attempts != 0 || got.Status != alertpush.StatusSending {
			t.Errorf("push = attempts %d status %s, want 0 and sending", got.Attempts, got.Status)
		}
	})

	t.Run("AdvanceCursor canceled skips RecordAttempt", func(t *testing.T) {
		f := newFixture(t)
		a := f.alert(t, true, false)
		f.register(t, "tok", false)
		if _, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base); err != nil {
			t.Fatal(err)
		}

		now := base
		spy := &attemptSpyRepo{Repository: f.store.AlertPushes(), advErr: context.Canceled}
		d := newDispatcher(f, &fakeSender{}, &now)
		d.Repo = spy

		d.RunOnce(context.Background())

		if spy.attemptCalls != 0 {
			t.Errorf("RecordAttempt calls = %d, want 0", spy.attemptCalls)
		}
	})

	t.Run("DeadlineExceeded still calls RecordAttempt", func(t *testing.T) {
		f := newFixture(t)
		a := f.alert(t, true, false)
		f.register(t, "tok", false)
		p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
		if err != nil {
			t.Fatal(err)
		}

		now := base
		spy := &attemptSpyRepo{Repository: f.store.AlertPushes()}
		d := newDispatcher(f, funcBatchSender{fn: func(context.Context, push.Notification, string) (push.BatchResult, error) {
			return push.BatchResult{}, fmt.Errorf("push: %w", context.DeadlineExceeded)
		}}, &now)
		d.Repo = spy

		d.RunOnce(context.Background())

		if spy.attemptCalls != 1 {
			t.Errorf("RecordAttempt calls = %d, want 1", spy.attemptCalls)
		}
		got, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
		if got.Attempts != 1 {
			t.Errorf("Attempts = %d, want 1", got.Attempts)
		}
	})
}

func newMaskedBatchDispatcher(t *testing.T, advErr error) (fixture, alertpush.Push, *attemptSpyRepo, *alertpush.Dispatcher, *time.Time) {
	t.Helper()
	f := newFixture(t)
	a := f.alert(t, true, false)
	for _, tok := range []string{"tok-one", "tok-two", "tok-three"} {
		f.register(t, tok, false)
	}
	p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	now := base
	spy := &attemptSpyRepo{Repository: f.store.AlertPushes(), advErr: advErr}
	sender := funcBatchSender{fn: func(_ context.Context, _ push.Notification, _ string) (push.BatchResult, error) {
		return push.BatchResult{Rejected: []push.Rejection{
			{Token: "**********", Reason: "BadDeviceToken"},
			{Token: "**********", Reason: "Unregistered"},
		}}, nil
	}}
	d := newDispatcher(f, sender, &now)
	d.Repo = spy
	d.Deliveries = deliveries.NewRecorder(f.store.Deliveries(), func() time.Time { return now }, nil)
	d.Deliveries.Start()
	return f, p, spy, d, &now
}

func assertPushAndDeliveryCounts(t *testing.T, f fixture, pushID, wantSub, wantFail, wantRowSub, wantRowFail int64) {
	t.Helper()
	ctx := context.Background()
	final, err := f.store.AlertPushes().Get(ctx, pushID)
	if err != nil {
		t.Fatal(err)
	}
	if final.DeviceCount != 3 || final.SubmittedCount != wantSub || final.FailedCount != wantFail {
		t.Fatalf("push counts = (devices=%d, submitted=%d, failed=%d), want (3, %d, %d)",
			final.DeviceCount, final.SubmittedCount, final.FailedCount, wantSub, wantFail)
	}
	if len(final.FailureReasons) != 2 {
		t.Fatalf("FailureReasons = %+v, want both distinct reasons kept", final.FailureReasons)
	}
	_, failedRows, _ := f.store.Deliveries().ListWithCount(ctx, deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusFailed)}, 1, 0)
	_, submittedRows, _ := f.store.Deliveries().ListWithCount(ctx, deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusSubmitted)}, 1, 0)
	if submittedRows != wantRowSub || failedRows != wantRowFail {
		t.Errorf("delivery rows = (submitted=%d, failed=%d), want (%d, %d)", submittedRows, failedRows, wantRowSub, wantRowFail)
	}
}

// TestDispatcherMultipleMaskedRejectionsDoNotCollide verifies that multiple
// identical masked inline rejections in the same batch attribute to distinct
// batch tokens instead of colliding on sha256("**********") in alert_push_failures.
func TestDispatcherMultipleMaskedRejectionsDoNotCollide(t *testing.T) {
	f, p, _, d, _ := newMaskedBatchDispatcher(t, nil)
	d.RunOnce(context.Background())
	d.Deliveries.Flush()
	assertPushAndDeliveryCounts(t, f, p.ID, 1, 2, 1, 2)
}

// TestDispatcherMaskedRejectionsResumeIdempotently verifies that resuming a
// page after a cursor-commit failure dedups attributed tokens in alert_push_failures.
func TestDispatcherMaskedRejectionsResumeIdempotently(t *testing.T) {
	f, p, spy, d, now := newMaskedBatchDispatcher(t, errors.New("temporary sqlite error"))
	d.RunOnce(context.Background())
	spy.advErr = nil
	*now = now.Add(alertpush.StuckAfter + time.Minute)
	d.RunOnce(context.Background())
	d.Deliveries.Flush()
	// Each of the two send attempts writes 3 delivery rows (1 submitted, 2 failed).
	assertPushAndDeliveryCounts(t, f, p.ID, 1, 2, 2, 4)
}

type claimCancelRepo struct {
	*attemptSpyRepo
	cancel context.CancelFunc
}

func (r *claimCancelRepo) Claim(ctx context.Context, now, stuckBefore time.Time) ([]alertpush.Push, error) {
	claimed, err := r.attemptSpyRepo.Claim(ctx, now, stuckBefore)
	r.cancel()
	return claimed, err
}

type alertCancelRepo struct {
	alerts.Repository
	cancel context.CancelFunc
}

func (r *alertCancelRepo) Get(context.Context, int64) (alerts.Alert, error) {
	r.cancel()
	return alerts.Alert{}, alerts.ErrNotFound
}

func TestDispatcherCanceledCtxUnrelatedErrorsWriteNothing(t *testing.T) {
	setup := func(t *testing.T, configure func(f fixture, d *alertpush.Dispatcher, spy *attemptSpyRepo, cancel context.CancelFunc)) (fixture, alertpush.Push, *attemptSpyRepo) {
		t.Helper()
		f := newFixture(t)
		a := f.alert(t, true, false)
		f.register(t, "tok-1", false)
		p, err := f.enq.Enqueue(context.Background(), a.ID, alertpush.AudienceAll, nil, base)
		if err != nil {
			t.Fatal(err)
		}
		now := base
		spy := &attemptSpyRepo{Repository: f.store.AlertPushes()}
		ctx, cancel := context.WithCancel(context.Background())
		d := newDispatcher(f, &fakeSender{}, &now)
		d.Repo = spy
		d.Deliveries = deliveries.NewRecorder(f.store.Deliveries(), func() time.Time { return now }, nil)
		d.Deliveries.Start()
		configure(f, d, spy, cancel)
		d.RunOnce(ctx)
		d.Deliveries.Flush()
		return f, p, spy
	}

	t.Run("SendBatch unrelated error records errored delivery rows and skips RecordAttempt", func(t *testing.T) {
		f, p, spy := setup(t, func(_ fixture, d *alertpush.Dispatcher, _ *attemptSpyRepo, cancel context.CancelFunc) {
			d.Sender = funcBatchSender{fn: func(context.Context, push.Notification, string) (push.BatchResult, error) {
				cancel()
				return push.BatchResult{}, errors.New("connection reset")
			}}
		})
		if spy.attemptCalls != 0 {
			t.Errorf("RecordAttempt calls = %d, want 0", spy.attemptCalls)
		}
		got, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
		if got.Attempts != 0 || got.Status != alertpush.StatusSending {
			t.Errorf("push = (attempts=%d, status=%s), want (0, sending)", got.Attempts, got.Status)
		}
		if _, errored, _ := f.store.Deliveries().ListWithCount(context.Background(), deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusErrored)}, 1, 0); errored != 1 {
			t.Errorf("errored delivery rows = %d, want 1 so delivery outcome matches canceled send", errored)
		}
	})

	t.Run("SendBatch nil after cancel records failed delivery rows and skips RecordFailure, AdvanceCursor, and complete", func(t *testing.T) {
		f, p, _ := setup(t, func(_ fixture, d *alertpush.Dispatcher, _ *attemptSpyRepo, cancel context.CancelFunc) {
			d.Sender = funcBatchSender{fn: func(context.Context, push.Notification, string) (push.BatchResult, error) {
				cancel()
				return push.BatchResult{Rejected: []push.Rejection{{Token: "tok-1", Reason: "BadDeviceToken"}}}, nil
			}}
		})
		got, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
		if got.BatchCursor != 0 || got.SubmittedCount != 0 || got.FailedCount != 0 || got.Status != alertpush.StatusSending {
			t.Errorf("push = %+v, want cursor/counts at 0 and status sending", got)
		}
		if _, failed, _ := f.store.Deliveries().ListWithCount(context.Background(), deliveries.Filter{RegionID: 1, Status: string(deliveries.StatusFailed)}, 1, 0); failed != 1 {
			t.Errorf("failed delivery rows = %d, want 1 so inline rejection outcome lands on delivery log", failed)
		}
	})

	for _, tc := range []struct {
		name      string
		configure func(f fixture, d *alertpush.Dispatcher, spy *attemptSpyRepo, cancel context.CancelFunc)
	}{
		{
			name: "Claim cancel skips nil-Sender StatusFailed completion",
			configure: func(_ fixture, d *alertpush.Dispatcher, spy *attemptSpyRepo, cancel context.CancelFunc) {
				d.Sender = nil
				d.Repo = &claimCancelRepo{attemptSpyRepo: spy, cancel: cancel}
			},
		},
		{
			name: "Alerts.Get ErrNotFound on canceled ctx skips StatusCanceled completion",
			configure: func(f fixture, d *alertpush.Dispatcher, _ *attemptSpyRepo, cancel context.CancelFunc) {
				d.Alerts = &alertCancelRepo{Repository: f.store.Alerts(), cancel: cancel}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p, _ := setup(t, tc.configure)
			got, _ := f.store.AlertPushes().Get(context.Background(), p.ID)
			if got.Status != alertpush.StatusSending {
				t.Errorf("Status = %s, want sending", got.Status)
			}
		})
	}
}
