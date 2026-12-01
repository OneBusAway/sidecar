package errreport_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/OneBusAway/sidecar/internal/errreport"
)

func TestCancelLevel(t *testing.T) {
	// shutdown mimics signal.NotifyContext since Go 1.26: the context is
	// cancelled with a cause, and net/http reports that cause rather than
	// context.Canceled.
	sigterm := errors.New("terminated signal received")
	shutdown, cancel := context.WithCancelCause(context.Background())
	cancel(sigterm)
	live := context.Background()

	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want slog.Level
	}{
		{"canceled", live, context.Canceled, slog.LevelWarn},
		{"wrapped canceled", live, fmt.Errorf("push: %w", context.Canceled), slog.LevelWarn},
		{"shutdown cause from net/http", shutdown, fmt.Errorf("push: gorush request failed: %w", sigterm), slog.LevelWarn},
		{"canceled on a cancelled ctx", shutdown, fmt.Errorf("store: %w", context.Canceled), slog.LevelWarn},
		{"unrelated failure on a cancelled ctx stays error", shutdown, errors.New("push: gorush returned status 500"), slog.LevelError},
		{"cause-shaped error on a live ctx stays error", live, sigterm, slog.LevelError},
		{"deadline exceeded is a real failure", live, context.DeadlineExceeded, slog.LevelError},
		{"wrapped deadline", live, fmt.Errorf("push: %w", context.DeadlineExceeded), slog.LevelError},
		{"deadline during shutdown stays error", shutdown, fmt.Errorf("push: %w", context.DeadlineExceeded), slog.LevelError},
		{"canceled and deadline together stays error", live, errors.Join(context.Canceled, context.DeadlineExceeded), slog.LevelError},
		{"plain failure", live, errors.New("gorush 502"), slog.LevelError},
		{"nil", shutdown, nil, slog.LevelError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errreport.CancelLevel(tc.ctx, tc.err); got != tc.want {
				t.Errorf("CancelLevel(%v) = %v, want %v", tc.err, got, tc.want)
			}
			wantCancel := tc.want == slog.LevelWarn
			if got := errreport.IsCancel(tc.ctx, tc.err); got != wantCancel {
				t.Errorf("IsCancel(%v) = %v, want %v", tc.err, got, wantCancel)
			}
		})
	}
}
