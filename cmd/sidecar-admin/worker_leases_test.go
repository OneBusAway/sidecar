package main

import (
	"strings"
	"testing"
	"time"
)

func TestWorkerLeasesReportsHeldAndExpiredWorkers(t *testing.T) {
	t.Parallel()
	path, store := newDB(t)
	now := time.Now()
	for _, row := range []struct {
		name string
		at   time.Time
	}{
		{name: "alarms", at: now},
		{name: "alert-pushes", at: now.Add(-2 * time.Hour)},
	} {
		acquired, err := store.Leases().Acquire(t.Context(), row.name, "sidecar-test", row.at, time.Hour)
		if err != nil || !acquired {
			t.Fatalf("seed %s lease: acquired=%t, err=%v", row.name, acquired, err)
		}
	}
	out, _, err := cli(t, path, "worker", "leases", "--require", "alarms")
	if err != nil {
		t.Fatalf("read worker leases: %v", err)
	}
	if !strings.Contains(out, "alarms\tstate=held\t") ||
		!strings.Contains(out, "alert-pushes\tstate=expired\t") {
		t.Errorf("worker lease output = %q", out)
	}
	_, _, err = cli(t, path, "worker", "leases", "--require", "alert-pushes")
	if err == nil || !strings.Contains(err.Error(), `required worker "alert-pushes" does not hold a current lease`) {
		t.Errorf("check expired lease = %v", err)
	}
}
