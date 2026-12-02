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

type scopedAttr struct {
	group string
	attr  slog.Attr
}

// Handler is a slog.Handler that passes every record to next and, for
// records at slog.LevelError or above, also to the Reporter -- even when
// next is configured to drop them, so an error always reaches the tracker.
// Attributes and groups added through WithAttrs/WithGroup reach both.
type Handler struct {
	next     slog.Handler
	reporter Reporter
	attrs    []scopedAttr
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
		for _, sa := range h.attrs {
			flattenAttr(attrs, sa.group, sa.attr)
		}
		r.Attrs(func(a slog.Attr) bool {
			flattenAttr(attrs, h.group, a)
			return true
		})
		h.reporter.Report(ctx, r.Message, attrs)
	}
	if !h.next.Enabled(ctx, r.Level) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func qualifyKey(prefix, k string) string {
	if prefix == "" {
		return k
	}
	return prefix + "." + k
}

func flattenAttr(dst map[string]any, prefix string, a slog.Attr) {
	if a.Equal(slog.Attr{}) {
		return
	}
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		// Groups with an empty key inline their members at the current prefix.
		if a.Key != "" {
			prefix = qualifyKey(prefix, a.Key)
		}
		for _, sub := range v.Group() {
			flattenAttr(dst, prefix, sub)
		}
		return
	}
	dst[qualifyKey(prefix, a.Key)] = v.Any()
}

// WithAttrs implements slog.Handler.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var add []scopedAttr
	for _, a := range attrs {
		if !a.Equal(slog.Attr{}) {
			// Remember the group open when these attrs were attached, matching
			// how slog's built-in handlers scope earlier WithAttrs calls.
			add = append(add, scopedAttr{group: h.group, attr: a})
		}
	}
	if len(add) == 0 {
		return h
	}
	c := *h
	c.next = h.next.WithAttrs(attrs)
	c.attrs = make([]scopedAttr, len(h.attrs)+len(add))
	copy(c.attrs, h.attrs)
	copy(c.attrs[len(h.attrs):], add)
	return &c
}

// WithGroup implements slog.Handler.
func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.next = h.next.WithGroup(name)
	c.group = qualifyKey(h.group, name)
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
