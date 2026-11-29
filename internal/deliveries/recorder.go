package deliveries

import (
	"context"
	"log/slog"
	"time"
)

// writeTimeout bounds one recording write. A send has already happened by
// the time its row is written, and the loop that sent it has more riders to
// serve: a store held by another writer must cost the loop at most this
// long, never the full busy timeout.
const writeTimeout = 500 * time.Millisecond

// Recorder writes delivery rows without ever failing or stalling a sender:
// every error is logged and dropped, each write runs under writeTimeout on
// a context detached from the caller's cancellation (the send it describes
// already went out), and a nil *Recorder is a no-op, which is how a
// deployment or test without recording wires it.
type Recorder struct {
	repo   Repository
	now    func() time.Time
	logger *slog.Logger
}

// NewRecorder builds a Recorder over repo.
func NewRecorder(repo Repository, now func() time.Time, logger *slog.Logger) *Recorder {
	if logger == nil {
		logger = slog.Default()
	}
	return &Recorder{repo: repo, now: now, logger: logger}
}

func (r *Recorder) writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
}

// Record writes ds, logging (never returning) a failure.
func (r *Recorder) Record(ctx context.Context, ds ...Delivery) {
	if r == nil || len(ds) == 0 {
		return
	}
	for i := range ds {
		ds[i].ErrorMessage = CleanReason(ds[i].ErrorMessage)
	}
	wctx, cancel := r.writeContext(ctx)
	defer cancel()
	if err := r.repo.Record(wctx, ds, r.now()); err != nil {
		r.logger.Warn("deliveries: record failed; the push itself was unaffected",
			"rows", len(ds), "kind", ds[0].Kind, "region_id", ds[0].RegionID, "err", err)
	}
}

// MarkFailed flips the row a gorush feedback notif_id names to failed.
func (r *Recorder) MarkFailed(ctx context.Context, notifID, reason string) {
	if r == nil || notifID == "" {
		return
	}
	wctx, cancel := r.writeContext(ctx)
	defer cancel()
	if _, err := r.repo.MarkFailedByNotifID(wctx, notifID, CleanReason(reason), r.now()); err != nil {
		r.logger.Info("deliveries: feedback not recorded", "err", err)
	}
}

// MarkAlertFailed flips the alert row for (push, token) to failed. The
// token is hashed here and never stored or logged.
func (r *Recorder) MarkAlertFailed(ctx context.Context, alertPushID int64, token, reason string) {
	if r == nil || token == "" {
		return
	}
	wctx, cancel := r.writeContext(ctx)
	defer cancel()
	if _, err := r.repo.MarkFailedByAlertToken(wctx, alertPushID, TokenHash(token), CleanReason(reason), r.now()); err != nil {
		r.logger.Info("deliveries: alert feedback not recorded", "push_id", alertPushID, "err", err)
	}
}

// Prune deletes rows older than Retention, logging the count or a failure.
func (r *Recorder) Prune(ctx context.Context) {
	if r == nil {
		return
	}
	n, err := r.repo.Prune(ctx, r.now().Add(-Retention))
	if err != nil {
		r.logger.Error("deliveries: prune failed", "err", err)
		return
	}
	if n > 0 {
		r.logger.Info("deliveries: pruned old push deliveries", "rows", n)
	}
}
