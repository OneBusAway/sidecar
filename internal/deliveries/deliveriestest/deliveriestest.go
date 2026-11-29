// Package deliveriestest is an in-memory deliveries.Repository for the
// sender packages' tests: they assert on the rows a send recorded without a
// database.
package deliveriestest

import (
	"context"
	"sync"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
)

// Memory records every Record call. Err, when set, fails every write (the
// sender must carry on regardless). Only Record and the two Mark methods
// are implemented; the console reads are the SQLite adapter's to test.
type Memory struct {
	deliveries.Repository

	mu     sync.Mutex
	rows   []deliveries.Delivery
	marked []string
	Err    error
}

// Record appends ds, or fails with Err.
func (m *Memory) Record(_ context.Context, ds []deliveries.Delivery, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.rows = append(m.rows, ds...)
	return nil
}

// MarkFailedByNotifID records the call as "notif:<id>=<reason>".
func (m *Memory) MarkFailedByNotifID(_ context.Context, notifID, reason string, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marked = append(m.marked, "notif:"+notifID+"="+reason)
	return true, m.Err
}

// MarkFailedByAlertToken records the call as "alert:<hash>=<reason>".
func (m *Memory) MarkFailedByAlertToken(_ context.Context, _ int64, tokenHash, reason string, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marked = append(m.marked, "alert:"+tokenHash+"="+reason)
	return true, m.Err
}

// Rows returns a copy of every recorded row.
func (m *Memory) Rows() []deliveries.Delivery {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]deliveries.Delivery(nil), m.rows...)
}

// Marked returns a copy of every Mark call.
func (m *Memory) Marked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.marked...)
}

// Recorder wraps m in a Recorder on a fixed clock.
func (m *Memory) Recorder() *deliveries.Recorder {
	return deliveries.NewRecorder(m, func() time.Time { return time.Unix(0, 0).UTC() }, nil)
}
