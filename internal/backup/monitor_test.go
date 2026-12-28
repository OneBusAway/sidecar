package backup_test

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/backup"
	"github.com/OneBusAway/sidecar/internal/errreport"
)

type logRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type captureHandler struct {
	mu      sync.Mutex
	records []logRecord
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, logRecord{level: r.Level, msg: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) snapshot() []logRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]logRecord, len(h.records))
	copy(out, h.records)
	return out
}

type fakeReporter struct {
	mu     sync.Mutex
	events []string
}

func (r *fakeReporter) Report(_ context.Context, msg string, _ map[string]any) {
	r.mu.Lock()
	r.events = append(r.events, msg)
	r.mu.Unlock()
}

func (r *fakeReporter) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

func newMonitorFixture(t *testing.T, runner backup.CommandRunner) (*backup.Monitor, *captureHandler, *fakeReporter) {
	t.Helper()
	logs := &captureHandler{}
	reporter := &fakeReporter{}
	logger := slog.New(errreport.New(logs, reporter))
	m := backup.NewMonitor(backup.CheckOptions{
		DBPath:         filepath.Join(t.TempDir(), "sidecar.db"),
		LitestreamPath: filepath.Join(t.TempDir(), "litestream"),
		ConfigPath:     filepath.Join(t.TempDir(), "litestream.yml"),
		MaxLag:         backup.DefaultMaxLag,
		Timeout:        backup.DefaultTimeout,
		RunCommand:     runner,
	}, logger)
	return m, logs, reporter
}

func okRunner(_ context.Context, _, _ string, args ...string) ([]byte, error) {
	if args[0] == "status" {
		return []byte(`[{"status":"ok","local_txid":"000000000000000a"}]`), nil
	}
	return []byte(`[{"level":0,"max_txid":"000000000000000a"}]`), nil
}

func laggingRunner(_ context.Context, _, _ string, args ...string) ([]byte, error) {
	if args[0] == "status" {
		return []byte(`[{"status":"ok","local_txid":"0000000000000014"}]`), nil
	}
	return []byte(`[{"level":0,"max_txid":"000000000000000a"}]`), nil
}

func TestMonitorEscalationRecoveryAndNewIncident(t *testing.T) {
	t.Parallel()

	var failing atomic.Bool
	m, logs, reporter := newMonitorFixture(t, func(ctx context.Context, exec, db string, args ...string) ([]byte, error) {
		if failing.Load() {
			return laggingRunner(ctx, exec, db, args...)
		}
		return okRunner(ctx, exec, db, args...)
	})

	ctx := context.Background()

	// Normal success emits no log and no Sentry event.
	m.RunOnce(ctx)
	if len(logs.snapshot()) != 0 || reporter.count() != 0 {
		t.Fatalf("healthy check logged %v (sentry=%d), want none", logs.snapshot(), reporter.count())
	}

	// 1st failure -> Warn only, not reported to Sentry.
	failing.Store(true)
	m.RunOnce(ctx)
	recs := logs.snapshot()
	if len(recs) != 1 || recs[0].level != slog.LevelWarn || recs[0].msg != "backup: replica check failed" {
		t.Fatalf("1st failure logs = %+v, want single Warn", recs)
	}
	if reporter.count() != 0 {
		t.Fatalf("1st failure reported to Sentry (%d), want 0", reporter.count())
	}
	if m.ConsecutiveFailures() != 1 {
		t.Fatalf("ConsecutiveFailures = %d, want 1", m.ConsecutiveFailures())
	}

	// Success after a single failure resets the counter without a recovery Info log.
	failing.Store(false)
	m.RunOnce(ctx)
	if m.ConsecutiveFailures() != 0 {
		t.Fatalf("ConsecutiveFailures after recovery from 1 failure = %d, want 0", m.ConsecutiveFailures())
	}
	if len(logs.snapshot()) != 1 {
		t.Fatalf("unexpected recovery log after unconfirmed failure: %+v", logs.snapshot())
	}

	// Start a confirmed incident: 1st failure (Warn), 2nd failure (Error), 3rd failure (Error).
	failing.Store(true)
	m.RunOnce(ctx) // 1 -> Warn
	m.RunOnce(ctx) // 2 -> Error (Sentry #1)
	m.RunOnce(ctx) // 3 -> Error (Sentry #2)
	recs = logs.snapshot()
	if len(recs) != 4 {
		t.Fatalf("got %d logs, want 4: %+v", len(recs), recs)
	}
	if recs[1].level != slog.LevelWarn || recs[2].level != slog.LevelError || recs[3].level != slog.LevelError {
		t.Fatalf("escalation levels = [%v, %v, %v], want [WARN, ERROR, ERROR]", recs[1].level, recs[2].level, recs[3].level)
	}
	if reporter.count() != 2 {
		t.Fatalf("Sentry report count = %d, want 2", reporter.count())
	}
	if m.ConsecutiveFailures() != 3 {
		t.Fatalf("ConsecutiveFailures = %d, want 3", m.ConsecutiveFailures())
	}

	// Recovery from confirmed incident logs Info exactly once, and subsequent healthy checks stay quiet.
	failing.Store(false)
	m.RunOnce(ctx)
	m.RunOnce(ctx)
	recs = logs.snapshot()
	if len(recs) != 5 {
		t.Fatalf("got %d logs after recovery + second healthy check, want 5: %+v", len(recs), recs)
	}
	if recs[4].level != slog.LevelInfo || recs[4].msg != "backup: replica check recovered" {
		t.Fatalf("recovery log = %+v, want Info 'backup: replica check recovered'", recs[4])
	}
	if m.ConsecutiveFailures() != 0 {
		t.Fatalf("ConsecutiveFailures after recovery = %d, want 0", m.ConsecutiveFailures())
	}

	// New incident after recovery follows the same Warn -> Error escalation policy.
	failing.Store(true)
	m.RunOnce(ctx) // 1 -> Warn
	m.RunOnce(ctx) // 2 -> Error (Sentry #3)
	recs = logs.snapshot()
	if len(recs) != 7 {
		t.Fatalf("got %d logs after new incident, want 7", len(recs))
	}
	if recs[5].level != slog.LevelWarn || recs[6].level != slog.LevelError {
		t.Fatalf("new incident levels = [%v, %v], want [WARN, ERROR]", recs[5].level, recs[6].level)
	}
	if reporter.count() != 3 {
		t.Fatalf("Sentry report count = %d, want 3", reporter.count())
	}
}

func TestMonitorCheckTimeoutCountsAsFailure(t *testing.T) {
	t.Parallel()

	logs := &captureHandler{}
	reporter := &fakeReporter{}
	logger := slog.New(errreport.New(logs, reporter))
	m := backup.NewMonitor(backup.CheckOptions{
		DBPath:         filepath.Join(t.TempDir(), "sidecar.db"),
		LitestreamPath: filepath.Join(t.TempDir(), "litestream"),
		ConfigPath:     filepath.Join(t.TempDir(), "litestream.yml"),
		MaxLag:         backup.DefaultMaxLag,
		Timeout:        15 * time.Millisecond,
		RunCommand: func(ctx context.Context, _, _ string, _ ...string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}, logger)

	ctx := context.Background()
	m.RunOnce(ctx) // 1st timeout -> Warn
	m.RunOnce(ctx) // 2nd timeout -> Error

	if m.ConsecutiveFailures() != 2 {
		t.Fatalf("ConsecutiveFailures = %d, want 2", m.ConsecutiveFailures())
	}
	recs := logs.snapshot()
	if len(recs) != 2 || recs[0].level != slog.LevelWarn || recs[1].level != slog.LevelError {
		t.Fatalf("timeout logs = %+v, want [WARN, ERROR]", recs)
	}
	if reporter.count() != 1 {
		t.Fatalf("Sentry reports = %d, want 1", reporter.count())
	}
}

func TestMonitorShutdownCancellationPreservesStateAndSkipsSentry(t *testing.T) {
	t.Parallel()

	var block atomic.Bool
	m, logs, reporter := newMonitorFixture(t, func(ctx context.Context, exec, db string, args ...string) ([]byte, error) {
		if block.Load() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return laggingRunner(ctx, exec, db, args...)
	})

	// Prime streak to 1 failure.
	m.RunOnce(context.Background())
	if m.ConsecutiveFailures() != 1 {
		t.Fatalf("initial ConsecutiveFailures = %d, want 1", m.ConsecutiveFailures())
	}

	// Cancel mid-check with an explicit shutdown cause (matching signal.NotifyContext).
	block.Store(true)
	cancelCtx, cancel := context.WithCancelCause(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel(errors.New("terminated signal received"))
	}()
	m.RunOnce(cancelCtx)

	if m.ConsecutiveFailures() != 1 {
		t.Fatalf("ConsecutiveFailures changed on shutdown cancel: got %d, want 1", m.ConsecutiveFailures())
	}
	if reporter.count() != 0 {
		t.Fatalf("shutdown cancellation reported to Sentry (%d), want 0", reporter.count())
	}
	recs := logs.snapshot()
	if len(recs) != 2 || recs[1].level != slog.LevelWarn || recs[1].msg != "backup: replica check canceled" {
		t.Fatalf("cancel log = %+v, want Warn 'backup: replica check canceled'", recs)
	}

	// Already-canceled context also leaves the counter untouched.
	m.RunOnce(cancelCtx)
	if m.ConsecutiveFailures() != 1 || reporter.count() != 0 {
		t.Fatalf("pre-canceled RunOnce altered state: failures=%d sentry=%d", m.ConsecutiveFailures(), reporter.count())
	}
}
