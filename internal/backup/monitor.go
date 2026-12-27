package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/OneBusAway/sidecar/internal/errreport"
)

// FailureAlertThreshold is the number of consecutive backup check failures
// required before the monitor escalates from Warn to Error (reported to
// Sentry via errreport).
const FailureAlertThreshold = 2

// Status is the latest completed check's process-local observation.
type Status struct {
	CheckedAt           time.Time
	Lag                 *uint64
	MaxLag              uint64
	ConsecutiveFailures int
}

// Monitor runs periodic read-only Litestream backup checks and tracks
// their outcomes in memory.
type Monitor struct {
	opts   CheckOptions
	now    func() time.Time
	logger *slog.Logger

	mu                  sync.Mutex
	checkedAt           time.Time
	result              Result
	consecutiveFailures int
}

// NewMonitor builds a Monitor that runs Check with opts and reports status
// through logger. A nil logger falls back to slog.DiscardHandler.
func NewMonitor(opts CheckOptions, now func() time.Time, logger *slog.Logger) *Monitor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Monitor{
		opts:   opts,
		now:    now,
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
		_, count := m.recordCheck(res, true)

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

	prev, _ := m.recordCheck(res, false)
	if prev >= FailureAlertThreshold {
		m.logger.Info("backup: replica check recovered",
			"previous_failures", prev,
			"local_txid", fmt.Sprintf("%016x", res.LocalTXID),
			"replica_txid", fmt.Sprintf("%016x", res.ReplicaTXID),
			"lag", res.Lag,
		)
	}
}

func (m *Monitor) recordCheck(res Result, failed bool) (previous, current int) {
	checkedAt := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	previous = m.consecutiveFailures
	m.checkedAt = checkedAt
	m.result = res
	if failed {
		m.consecutiveFailures++
	} else {
		m.consecutiveFailures = 0
	}
	return previous, m.consecutiveFailures
}

// Status returns a consistent snapshot of the latest completed check.
func (m *Monitor) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := Status{
		CheckedAt: m.checkedAt, MaxLag: m.opts.MaxLag, ConsecutiveFailures: m.consecutiveFailures,
	}
	if m.result.HasPositions {
		lag := m.result.Lag
		status.Lag = &lag
	}
	return status
}

// ConsecutiveFailures returns the current in-memory failure streak.
func (m *Monitor) ConsecutiveFailures() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.consecutiveFailures
}
