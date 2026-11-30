package liveactivities_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/push"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// syncBuffer is a goroutine-safe log sink (checks run concurrently).
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// recordPushFailRepo fails RecordPush with err.
type recordPushFailRepo struct {
	*fakeRepo
	err error
}

func (r recordPushFailRepo) RecordPush(context.Context, int64, liveactivities.ContentState, time.Time) error {
	return r.err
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
			var buf syncBuffer
			h.u.Logger = slog.New(slog.NewTextHandler(&buf, nil))
			h.cycle()
			if got := logsAt(t, buf.String(), "liveactivities: update push failed"); got != tc.want {
				t.Errorf("level = %s, want %s", got, tc.want)
			}
		})
		t.Run("record push/"+tc.name, func(t *testing.T) {
			h := newHarness(t, &fakeSender{}, activity(1, "1_570"))
			repo := recordPushFailRepo{fakeRepo: h.repo, err: tc.err}
			var buf syncBuffer
			u := liveactivities.NewUpdater(repo,
				fakeRegions{regions: map[int64]regions.Region{1: {ID: 1, OBABaseURL: "https://example.org/", OBAAPIKey: "k"}}},
				&fakeOBA{fn: func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
					return []obaapi.StopArrival{upcoming(5 * time.Minute)}, nil
				}}, h.sender, h.clk.now, slog.New(slog.NewTextHandler(&buf, nil)))
			h.clk.advance(time.Minute)
			u.CheckAll(context.Background())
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
	h := newHarness(t, &fakeSender{}, activity(1, "1_570"))
	var buf syncBuffer
	u := liveactivities.NewUpdater(h.repo,
		fakeRegions{regions: map[int64]regions.Region{1: {ID: 1, OBABaseURL: "https://example.org/", OBAAPIKey: "k"}}},
		&fakeOBA{fn: func(obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
			return []obaapi.StopArrival{upcoming(5 * time.Minute)}, nil
		}}, cancelingSender{cancel: cancel, cause: errors.New("terminated signal received")},
		h.clk.now, slog.New(slog.NewTextHandler(&buf, nil)))
	h.clk.advance(time.Minute)
	u.CheckAll(ctx)
	if got := logsAt(t, buf.String(), "liveactivities: update push failed"); got != "level=WARN" {
		t.Errorf("level = %s, want level=WARN", got)
	}
}
