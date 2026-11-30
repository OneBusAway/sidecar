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
	cases := []struct {
		name string
		err  error
		want slog.Level
	}{
		{"canceled", context.Canceled, slog.LevelWarn},
		{"wrapped canceled", fmt.Errorf("push: %w", context.Canceled), slog.LevelWarn},
		{"deadline exceeded is a real failure", context.DeadlineExceeded, slog.LevelError},
		{"wrapped deadline", fmt.Errorf("push: %w", context.DeadlineExceeded), slog.LevelError},
		{"canceled and deadline together stays error", errors.Join(context.Canceled, context.DeadlineExceeded), slog.LevelError},
		{"plain failure", errors.New("gorush 502"), slog.LevelError},
		{"nil", nil, slog.LevelError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errreport.CancelLevel(tc.err); got != tc.want {
				t.Errorf("CancelLevel(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
