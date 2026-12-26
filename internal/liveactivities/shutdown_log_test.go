package liveactivities_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/push"
)

// captureLogs points the harness's updater at a text log it returns. A
// plain buffer is enough: slog's handler serializes the concurrent checks'
// writes, and the tests read only after CheckAll returns.
func (h *harness) captureLogs() *bytes.Buffer {
	var buf bytes.Buffer
	h.u.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	return &buf
}

// recordPushFailRepo fails RecordPush with err.
type recordPushFailRepo struct {
	*fakeRepo
	err error
}

func (r recordPushFailRepo) RecordPush(context.Context, int64, int64, liveactivities.ContentState, time.Time) (bool, error) {
	return false, r.err
}

func logsAt(t *testing.T, out, msg string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, msg) {
			for _, lvl := range []string{"level=ERROR", "level=WARN", "level=INFO"} {
				if strings.Contains(line, lvl) {
					return lvl
				}
			}
		}
	}
	t.Fatalf("no log line containing %q in:\n%s", msg, out)
	return ""
}

func TestShutdownCancellationLogsBelowError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"canceled", fmt.Errorf("push: gorush request failed: %w", context.Canceled), "level=WARN"},
		{"deadline exceeded stays error", fmt.Errorf("push: gorush request failed: %w", context.DeadlineExceeded), "level=ERROR"},
		{"gorush 5xx stays error", errors.New("push: gorush returned 502"), "level=ERROR"},
	}
	for _, tc := range cases {
		t.Run("update push/"+tc.name, func(t *testing.T) {
			h := newHarness(t, &fakeSender{err: tc.err}, activity(1, "1_570"))
			buf := h.captureLogs()
			h.cycle()
			if got := logsAt(t, buf.String(), "liveactivities: update push failed"); got != tc.want {
				t.Errorf("level = %s, want %s", got, tc.want)
			}
		})
		t.Run("record push/"+tc.name, func(t *testing.T) {
			h := newHarness(t, &fakeSender{}, activity(1, "1_570"))
			h.u.Repo = recordPushFailRepo{fakeRepo: h.repo, err: tc.err}
			buf := h.captureLogs()
			h.cycle()
			if got := logsAt(t, buf.String(), "liveactivities: record push"); got != tc.want {
				t.Errorf("level = %s, want %s", got, tc.want)
			}
		})
	}
}

// cancelingSender stands in for a gorush request cut off by SIGTERM: it
// cancels the root context with a cause, as signal.NotifyContext does since
// Go 1.26, and returns what net/http then reports -- the cause, not
// context.Canceled.
type cancelingSender struct {
	cancel context.CancelCauseFunc
	cause  error
}

func (s cancelingSender) SendLiveActivity(ctx context.Context, _ push.LiveActivityPush) error {
	s.cancel(s.cause)
	return fmt.Errorf("push: gorush request failed: %w", context.Cause(ctx))
}

func TestSignalCauseCancellationLogsBelowError(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	h := newHarness(t, nil, activity(1, "1_570"))
	h.u.Sender = cancelingSender{cancel: cancel, cause: errors.New("terminated signal received")}
	buf := h.captureLogs()
	h.clk.advance(time.Minute)
	h.u.CheckAll(ctx)
	if got := logsAt(t, buf.String(), "liveactivities: update push failed"); got != "level=WARN" {
		t.Errorf("level = %s, want level=WARN", got)
	}
}
