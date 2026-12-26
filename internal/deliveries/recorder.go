package deliveries

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OneBusAway/sidecar/internal/errreport"
)

const (
	// defaultBuffer is how many operations may wait for the writer. A full
	// alert page is 500 rows in one operation, so this is far more than a
	// healthy store ever has queued.
	defaultBuffer = 8192
	// maxBatch bounds how many queued operations one writer pass applies.
	maxBatch = 256
	// writeTimeout bounds one store call on the writer goroutine. It is off
	// every send path, so it only stops a wedged store from pinning the
	// writer forever; SQLite's busy handler may run past it.
	writeTimeout = 30 * time.Second
	// dropLogEvery rate-limits the "rows dropped" warning.
	dropLogEvery = time.Minute

	// PruneBatchSize is how many rows one retention DELETE removes.
	PruneBatchSize = 5000
	// prunePause separates retention batches so other writers get the lock.
	prunePause = 50 * time.Millisecond
)

// op is one queued write. Exactly one of its shapes is set: rows (insert),
// notifID (flip one row), pushID with outcomes (flip alert rows), or flush
// (a barrier that is closed once everything before it is applied).
type op struct {
	rows     []Delivery
	notifID  string
	status   Status
	reason   string
	pushID   int64
	outcomes []TokenOutcome
	flush    chan struct{}
}

// Recorder writes delivery rows without ever failing or stalling a sender.
// Every call only enqueues: one writer goroutine (Start) owns the store and
// applies operations in the order they were enqueued, batching inserts.
// When the buffer is full an operation is dropped, counted and logged at
// most once a minute; a store error is logged and dropped. A sender
// therefore never waits on SQLite -- not its lock, not its busy timeout.
//
// Order is the correctness argument for feedback: a sender records its row
// (Begin, or Record before SendBatch) before the push goes out, gorush can
// only report a bounce after that, and the webhook's flip is enqueued on the
// same queue -- so the insert is always applied first. A nil *Recorder is a
// no-op.
type Recorder struct {
	// DefaultAPNSEnvironment is the gateway's route for an iOS notification
	// with no explicit sandbox flag. Empty means unknown. Configure it
	// before using the recorder.
	DefaultAPNSEnvironment APNSEnvironment

	repo   Repository
	now    func() time.Time
	logger *slog.Logger

	ch       chan op
	done     chan struct{}
	finished chan struct{}
	start    sync.Once
	stop     sync.Once
	started  atomic.Bool

	dropped     atomic.Int64
	dropLogMu   sync.Mutex
	hasDropLog  bool
	lastDropLog time.Time
}

// NewRecorder builds a Recorder over repo with the default buffer. Nothing
// is written until Start.
func NewRecorder(repo Repository, now func() time.Time, logger *slog.Logger) *Recorder {
	return NewRecorderWithBuffer(repo, now, logger, defaultBuffer)
}

// NewRecorderWithBuffer is NewRecorder with an explicit queue size.
func NewRecorderWithBuffer(repo Repository, now func() time.Time, logger *slog.Logger, buffer int) *Recorder {
	if logger == nil {
		logger = slog.Default()
	}
	if buffer < 1 {
		buffer = 1
	}
	return &Recorder{
		repo: repo, now: now, logger: logger,
		ch: make(chan op, buffer), done: make(chan struct{}), finished: make(chan struct{}),
	}
}

// APNSEnvironmentFor returns the APNs route known when sending an attempt.
func (r *Recorder) APNSEnvironmentFor(platform Platform, sandbox bool) APNSEnvironment {
	if platform != PlatformIOS {
		return ""
	}
	if sandbox {
		return APNSSandbox
	}
	if r == nil {
		return ""
	}
	return r.DefaultAPNSEnvironment
}

// Start launches the writer goroutine. Calling it again does nothing.
func (r *Recorder) Start() {
	if r == nil {
		return
	}
	r.start.Do(func() {
		r.started.Store(true)
		go r.run()
	})
}

// Close stops accepting operations, applies what is already queued, and
// waits for the writer to finish or ctx to end.
func (r *Recorder) Close(ctx context.Context) {
	if r == nil {
		return
	}
	r.stop.Do(func() { close(r.done) })
	if !r.started.Load() {
		return
	}
	select {
	case <-r.finished:
	case <-ctx.Done():
	}
}

// Flush blocks until every operation enqueued before it has been applied
// (or the Recorder is closed). Tests use it; senders never need it.
func (r *Recorder) Flush() {
	if r == nil || !r.started.Load() {
		return
	}
	barrier := make(chan struct{})
	select {
	case r.ch <- op{flush: barrier}:
	case <-r.done:
		return
	}
	select {
	case <-barrier:
	case <-r.finished:
	}
}

// Dropped is how many operations were discarded because the queue was full
// or the Recorder closed.
func (r *Recorder) Dropped() int64 {
	if r == nil {
		return 0
	}
	return r.dropped.Load()
}

func (r *Recorder) enqueue(o op) {
	select {
	case <-r.done:
		r.drop()
		return
	default:
	}
	select {
	case r.ch <- o:
	default:
		r.drop()
	}
}

func (r *Recorder) drop() {
	r.dropLogMu.Lock()
	total := r.dropped.Add(1)
	now := r.now()
	// Compare time.Time values rather than Unix seconds so production time.Now()
	// uses Go's monotonic clock, immune to wall-clock steps; if a non-monotonic
	// clock jumps backward, reset instead of silencing warnings until wall time
	// catches up. Tracking hasDropLog separately also logs drops near Unix epoch 0.
	shouldLog := !r.hasDropLog || now.Sub(r.lastDropLog) >= dropLogEvery || now.Before(r.lastDropLog)
	if shouldLog {
		r.lastDropLog = now
		r.hasDropLog = true
	}
	r.dropLogMu.Unlock()
	if shouldLog {
		r.logger.Warn("deliveries: queue full; delivery rows dropped (pushes are unaffected)", "dropped_total", total)
	}
}

// Record enqueues rows, stamped with the current instant.
func (r *Recorder) Record(ds ...Delivery) {
	if r == nil || len(ds) == 0 {
		return
	}
	at := r.now().UTC()
	rows := make([]Delivery, len(ds))
	for i, d := range ds {
		d.ErrorMessage = CleanReason(d.ErrorMessage)
		if d.At.IsZero() {
			d.At = at
		}
		rows[i] = d
	}
	r.enqueue(op{rows: rows})
}

// MarkNotif flips the submitted row carrying notifID to status with reason.
func (r *Recorder) MarkNotif(notifID string, status Status, reason string) {
	if r == nil || notifID == "" {
		return
	}
	r.enqueue(op{notifID: notifID, status: status, reason: CleanReason(reason)})
}

// MarkFailed is MarkNotif to failed: a gorush bounce.
func (r *Recorder) MarkFailed(notifID, reason string) {
	r.MarkNotif(notifID, StatusFailed, reason)
}

// MarkAlert flips alert rows of one push by token hash.
func (r *Recorder) MarkAlert(pushID int64, outcomes []TokenOutcome) {
	if r == nil || len(outcomes) == 0 {
		return
	}
	cleaned := make([]TokenOutcome, len(outcomes))
	for i, o := range outcomes {
		o.Reason = CleanReason(o.Reason)
		cleaned[i] = o
	}
	r.enqueue(op{pushID: pushID, outcomes: cleaned})
}

// MarkAlertFailed flips the alert row for (push, token) to failed. The token
// is hashed here and never stored or logged.
func (r *Recorder) MarkAlertFailed(pushID int64, token, reason string) {
	if r == nil || token == "" {
		return
	}
	r.MarkAlert(pushID, []TokenOutcome{{Hash: TokenHash(token), Status: StatusFailed, Reason: reason}})
}

// Attempt is one single-device send recorded before it went out. A nil
// *Attempt (from a nil Recorder) is a no-op.
type Attempt struct {
	r   *Recorder
	d   Delivery
	pre bool
}

// Begin records d as submitted under a fresh notif_id before the send, so
// the row exists before gorush can report on it. The caller stamps
// NotifID() on the request and reports the outcome with Finish.
func (r *Recorder) Begin(d Delivery) *Attempt {
	if r == nil {
		return nil
	}
	a := &Attempt{r: r, d: d}
	a.d.Status = StatusSubmitted
	if id, err := NewNotifID(d.Kind); err == nil {
		a.d.NotifID, a.pre = id, true
		r.Record(a.d)
	}
	return a
}

// NotifID is the id to stamp on the request; "" for a nil Attempt.
func (a *Attempt) NotifID() string {
	if a == nil {
		return ""
	}
	return a.d.NotifID
}

// Finish reports the send's outcome: errored or failed flip the
// pre-recorded row; submitted leaves it. Without a notif_id (the entropy
// source failed) the row is recorded now instead, outcome included.
func (a *Attempt) Finish(status Status, reason string) {
	if a == nil {
		return
	}
	if a.pre {
		if status != StatusSubmitted {
			a.r.MarkNotif(a.d.NotifID, status, reason)
		}
		return
	}
	a.d.Status, a.d.ErrorMessage = status, reason
	a.r.Record(a.d)
}

// run is the writer goroutine.
func (r *Recorder) run() {
	defer close(r.finished)
	for {
		select {
		case first := <-r.ch:
			batch := []op{first}
		fill:
			for len(batch) < maxBatch {
				select {
				case o := <-r.ch:
					batch = append(batch, o)
				default:
					break fill
				}
			}
			r.apply(batch)
		case <-r.done:
			for {
				select {
				case o := <-r.ch:
					r.apply([]op{o})
				default:
					return
				}
			}
		}
	}
}

// apply runs a batch in order, coalescing consecutive inserts into one
// transaction.
func (r *Recorder) apply(batch []op) {
	var pending []Delivery
	flushInserts := func() {
		if len(pending) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		defer cancel()
		if err := r.repo.Record(ctx, pending, r.now()); err != nil {
			r.logger.Warn("deliveries: record failed; the pushes themselves were unaffected",
				"rows", len(pending), "kind", pending[0].Kind, "region_id", pending[0].RegionID, "err", err)
		}
		pending = nil
	}
	for _, o := range batch {
		switch {
		case o.rows != nil:
			pending = append(pending, o.rows...)
			continue
		case o.flush != nil:
			flushInserts()
			close(o.flush)
			continue
		}
		flushInserts()
		r.applyMark(o)
	}
	flushInserts()
}

func (r *Recorder) applyMark(o op) {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	var err error
	if o.notifID != "" {
		_, err = r.repo.MarkByNotifID(ctx, o.notifID, o.status, o.reason, r.now())
	} else {
		_, err = r.repo.MarkAlertTokens(ctx, o.pushID, o.outcomes, r.now())
	}
	if err != nil {
		r.logger.Info("deliveries: outcome not recorded", "push_id", o.pushID, "err", err)
	}
}

// Prune deletes rows older than Retention in batches of PruneBatchSize with
// a short pause between them, so retention never holds the write lock for
// long. It runs on the maintenance loop, not the writer.
func (r *Recorder) Prune(ctx context.Context) {
	if r == nil {
		return
	}
	cutoff := r.now().Add(-Retention)
	var total int64
	for {
		n, err := r.repo.PruneBatch(ctx, cutoff, PruneBatchSize)
		if err != nil {
			r.logger.Log(ctx, errreport.CancelLevel(ctx, err), "deliveries: prune failed", "pruned", total, "err", err)
			return
		}
		total += n
		if n < PruneBatchSize {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(prunePause):
		}
	}
	if total > 0 {
		r.logger.Info("deliveries: pruned old push deliveries", "rows", total)
	}
}
