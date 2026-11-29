// Package deliveriestest is an in-memory deliveries.Repository for the
// sender packages' tests: they assert on the rows a send recorded without a
// database.
package deliveriestest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
)

// Memory applies writes to an in-memory table the way the SQLite adapter
// does (only submitted rows move). Err, when set, fails every write (the
// sender must carry on regardless). The console reads are the SQLite
// adapter's to test.
type Memory struct {
	deliveries.Repository

	mu   sync.Mutex
	rows []deliveries.Delivery
	Err  error
	rec  *deliveries.Recorder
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

// MarkByNotifID moves the submitted row with notifID.
func (m *Memory) MarkByNotifID(_ context.Context, notifID string, status deliveries.Status, reason string, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return false, m.Err
	}
	for i := range m.rows {
		if m.rows[i].NotifID == notifID && m.rows[i].Status == deliveries.StatusSubmitted {
			m.rows[i].Status, m.rows[i].ErrorMessage = status, reason
			return true, nil
		}
	}
	return false, nil
}

// MarkAlertTokens moves the newest submitted row of the push per hash.
func (m *Memory) MarkAlertTokens(_ context.Context, pushID int64, outcomes []deliveries.TokenOutcome, _ time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return 0, m.Err
	}
	var moved int64
	for _, o := range outcomes {
		for i := len(m.rows) - 1; i >= 0; i-- {
			r := &m.rows[i]
			if r.AlertPushID != nil && *r.AlertPushID == pushID && r.TokenHash == o.Hash && r.Status == deliveries.StatusSubmitted {
				r.Status, r.ErrorMessage = o.Status, o.Reason
				moved++
				break
			}
		}
	}
	return moved, nil
}

// Rows flushes the Recorder (if one was started) and returns a copy of
// every row.
func (m *Memory) Rows() []deliveries.Delivery {
	m.rec.Flush()
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]deliveries.Delivery(nil), m.rows...)
}

// Recorder starts a Recorder over m on a fixed clock, closed at test end.
func (m *Memory) Recorder(t testing.TB) *deliveries.Recorder {
	t.Helper()
	m.rec = deliveries.NewRecorder(m, func() time.Time { return time.Unix(0, 0).UTC() }, nil)
	m.rec.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		m.rec.Close(ctx)
	})
	return m.rec
}
