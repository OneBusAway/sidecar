// Package errreport forwards error-level log records to an external error
// tracker. It hangs off slog rather than off call sites so that every
// existing Logger.Error in a handler or background loop becomes a tracked
// event with no per-site wiring, and so that tests can observe reporting
// through a fake Reporter instead of a network. The one per-site decision
// is the level: work cut off by its context's cancellation (shutdown, a
// client going away) should log at CancelLevel(ctx, err) instead of Error.
package errreport

import (
	"context"
	"errors"
	"log/slog"
)

// Reporter receives one error-level record at a time. Attrs are the
// record's flattened attributes; implementations must not block for long,
// since they run on the logging call's goroutine.
type Reporter interface {
	Report(ctx context.Context, msg string, attrs map[string]any)
}

// Handler is a slog.Handler that passes every record to next and, for
// records at slog.LevelError or above, also to the Reporter -- even when
// next is configured to drop them, so an error always reaches the tracker.
// Attributes and groups added through WithAttrs/WithGroup reach both.
type Handler struct {
	next     slog.Handler
	reporter Reporter
	attrs    []slog.Attr
	group    string
}

// New wraps next so error records also reach reporter.
func New(next slog.Handler, reporter Reporter) *Handler {
	return &Handler{next: next, reporter: reporter}
}

// Enabled implements slog.Handler.
func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelError || h.next.Enabled(ctx, level)
}

// Handle implements slog.Handler.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		attrs := make(map[string]any, r.NumAttrs()+len(h.attrs))
		for _, a := range h.attrs {
			attrs[a.Key] = a.Value.Resolve().Any()
		}
		r.Attrs(func(a slog.Attr) bool {
			attrs[h.key(a.Key)] = a.Value.Resolve().Any()
			return true
		})
		h.reporter.Report(ctx, r.Message, attrs)
	}
	if !h.next.Enabled(ctx, r.Level) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h *Handler) key(k string) string {
	if h.group == "" {
		return k
	}
	return h.group + "." + k
}

// WithAttrs implements slog.Handler.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.next = h.next.WithAttrs(attrs)
	// Keys are qualified with the group open at the time they were added,
	// matching how slog's own handlers scope earlier attrs.
	c.attrs = append([]slog.Attr(nil), h.attrs...)
	for _, a := range attrs {
		c.attrs = append(c.attrs, slog.Attr{Key: h.key(a.Key), Value: a.Value})
	}
	return &c
}

// WithGroup implements slog.Handler.
func (h *Handler) WithGroup(name string) slog.Handler {
	c := *h
	c.next = h.next.WithGroup(name)
	c.group = h.key(name)
	return &c
}

// IsCancel reports whether err represents a context cancellation -- either
// context.Canceled or ctx's own cancellation cause -- rather than a deadline
// exceeded or an operational failure.
//
// Any error wrapping context.Canceled counts, even when ctx itself is still
// live: that is how a cache waiter reports that its caller went away. Because
// background loops (alert push dispatcher, Live Activity updater, ghost bus
// snapshots) use IsCancel to decide whether to skip counting a failure -- not
// just which log level to use -- callers should keep this in mind.
//
// The error alone is not enough to recognize a shutdown: the root context
// comes from signal.NotifyContext, which since Go 1.26 cancels with a cause
// describing the signal, and net/http reports context.Cause(ctx) rather than
// context.Canceled -- so a request or push cut off by SIGTERM wraps only the
// "terminated signal received" cause. Matching err against ctx's own cause
// catches that while leaving an unrelated failure on a cancelled ctx as false
// (logged at Error).
func IsCancel(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Cause(ctx))
}

// CancelLevel is the slog level to log err at, where err came from work run
// under ctx: slog.LevelWarn when IsCancel(ctx, err) is true (so shutdown and
// caller cancellations never reach the tracker), and slog.LevelError for
// everything else, including context.DeadlineExceeded -- a per-request timeout
// is a real failure. See IsCancel for how cancellation is matched.
func CancelLevel(ctx context.Context, err error) slog.Level {
	if IsCancel(ctx, err) {
		return slog.LevelWarn
	}
	return slog.LevelError
}
