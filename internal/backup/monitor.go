package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/OneBusAway/sidecar/internal/errreport"
)

// FailureAlertThreshold is the number of consecutive backup check failures
// required before the monitor escalates from Warn to Error (reported to
// Sentry via errreport).
const FailureAlertThreshold = 2

// Monitor runs periodic read-only Litestream backup checks and tracks
// consecutive failures in memory.
type Monitor struct {
	opts   CheckOptions
	logger *slog.Logger

	mu                  sync.Mutex
	consecutiveFailures int
}

// NewMonitor builds a Monitor that runs Check with opts and reports status
// through logger. A nil logger falls back to slog.DiscardHandler.
func NewMonitor(opts CheckOptions, logger *slog.Logger) *Monitor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Monitor{
		opts:   opts,
		logger: logger,
	}
}

// RunOnce executes a single backup check cycle. Shutdown cancellations leave
// the consecutive failure counter untouched and never log at Error level.
func (m *Monitor) RunOnce(ctx context.Context) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}

	res, err := Check(ctx, m.opts)
	if err != nil {
		if errreport.IsCancel(ctx, err) || errors.Is(ctx.Err(), context.Canceled) {
			m.logger.Warn("backup: replica check canceled", "err", err)
			return
		}
		m.mu.Lock()
		m.consecutiveFailures++
		count := m.consecutiveFailures
		m.mu.Unlock()

		attrs := []any{
			"consecutive_failures", count,
			"err", err,
		}
		if res.HasPositions {
			attrs = append(attrs,
				"local_txid", fmt.Sprintf("%016x", res.LocalTXID),
				"replica_txid", fmt.Sprintf("%016x", res.ReplicaTXID),
				"lag", res.Lag,
				"max_lag", m.opts.MaxLag,
			)
		}
		if count >= FailureAlertThreshold {
			m.logger.Error("backup: replica check failed", attrs...)
			return
		}
		m.logger.Warn("backup: replica check failed", attrs...)
		return
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}

	m.mu.Lock()
	prev := m.consecutiveFailures
	m.consecutiveFailures = 0
	m.mu.Unlock()

	if prev >= FailureAlertThreshold {
		m.logger.Info("backup: replica check recovered",
			"previous_failures", prev,
			"local_txid", fmt.Sprintf("%016x", res.LocalTXID),
			"replica_txid", fmt.Sprintf("%016x", res.ReplicaTXID),
			"lag", res.Lag,
		)
	}
}

// ConsecutiveFailures returns the current in-memory failure streak.
func (m *Monitor) ConsecutiveFailures() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.consecutiveFailures
}
