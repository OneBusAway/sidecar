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

// CancelLevel is the slog level to log err at, where err came from work run
// under ctx. A failure caused by cancellation is what every in-flight call
// reports when the process is shutting down (a deploy's SIGTERM cancels the
// root context), so it is logged at Warn and never reaches the tracker. Any
// error wrapping context.Canceled counts, whether or not ctx itself is done:
// that is also how a cache waiter reports its caller going away. Everything
// else, including context.DeadlineExceeded -- a per-request
// timeout is a real failure -- is slog.LevelError.
//
// The error alone is not enough to recognize a shutdown: the root context
// comes from signal.NotifyContext, which since Go 1.26 cancels with a cause
// describing the signal, and net/http reports context.Cause(ctx) rather than
// context.Canceled -- so a push cut off by SIGTERM wraps only the
// "terminated signal received" cause. Matching err against ctx's own cause
// catches that while leaving an unrelated failure on a cancelled ctx at Error.
func CancelLevel(ctx context.Context, err error) slog.Level {
	if errors.Is(err, context.DeadlineExceeded) {
		return slog.LevelError
	}
	if errors.Is(err, context.Canceled) {
		return slog.LevelWarn
	}
	if errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Cause(ctx)) {
		return slog.LevelWarn
	}
	return slog.LevelError
}
