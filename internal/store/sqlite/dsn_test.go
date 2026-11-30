package sqlite

import (
	"strings"
	"testing"
)

// TestDSNBusyTimeoutPrecedesJournalModeWAL pins the _pragma order in dsn:
// busy_timeout(5000) must come before journal_mode(WAL) so the lock-timeout
// is in effect when WAL mode is negotiated on connection open. On
// modernc.org/sqlite v1.56.0 _pragma is not executed in query-string order
// (it is sorted, busy_timeout first), so this guards both the explicit
// ordering here and any version that honors query-string order.
func TestDSNBusyTimeoutPrecedesJournalModeWAL(t *testing.T) {
	s := dsn("test.db")
	busy := strings.Index(s, "_pragma=busy_timeout(5000)")
	wal := strings.Index(s, "_pragma=journal_mode(WAL)")
	if busy < 0 {
		t.Fatalf("dsn missing _pragma=busy_timeout(5000): %s", s)
	}
	if wal < 0 {
		t.Fatalf("dsn missing _pragma=journal_mode(WAL): %s", s)
	}
	if busy >= wal {
		t.Fatalf("_pragma=busy_timeout(5000) must precede _pragma=journal_mode(WAL); got busy=%d wal=%d in %s", busy, wal, s)
	}
}
