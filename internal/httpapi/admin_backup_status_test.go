package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/backup"
)

func TestAdminBackupStatusReportsUnconfiguredMonitor(t *testing.T) {
	t.Parallel()
	f := newAdminFixture(t)
	const path = "/api/admin/v1/backup_status"
	got := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	if got["state"] != "unconfigured" || got["checked_at"] != nil {
		t.Errorf("backup status = %v, want an unconfigured monitor", got)
	}
	if rec := sendTo(f.handler, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous backup status response = %d, want 401", rec.Code)
	}
	token := f.mintRegionKey(t, regionPuget)
	if rec := sendBearer(f.handler, http.MethodGet, path, "", "Bearer "+token); rec.Code != http.StatusForbidden {
		t.Errorf("regional backup status response = %d, want 403", rec.Code)
	}
}

func TestAdminBackupStatusReportsLatestCompletedCheck(t *testing.T) {
	t.Parallel()
	now := testNow
	var local, replica string
	monitor := backup.NewMonitor(backup.CheckOptions{
		DBPath:         filepath.Join(t.TempDir(), "sidecar.db"),
		LitestreamPath: backup.DefaultLitestreamPath,
		ConfigPath:     backup.DefaultConfigPath,
		MaxLag:         5,
		Timeout:        backup.DefaultTimeout,
		RunCommand: func(_ context.Context, _, _ string, args ...string) ([]byte, error) {
			switch {
			case local == "":
				return nil, errors.New("fixture could not read local replication status")
			case args[0] == "status":
				return []byte(`[{"status":"ok","local_txid":"` + local + `"}]`), nil
			default:
				return []byte(`[{"level":0,"max_txid":"` + replica + `"}]`), nil
			}
		},
	}, func() time.Time { return now }, slog.New(slog.DiscardHandler))
	f := newAdminFixtureWithDeps(t, func(deps *Deps) { deps.BackupMonitor = monitor })
	const path = "/api/admin/v1/backup_status"
	read := func() map[string]any {
		t.Helper()
		response := f.do(http.MethodGet, path, "")
		if cache := response.Header().Get("Cache-Control"); cache != "no-store" {
			t.Errorf("backup status cache control = %q, want no-store", cache)
		}
		return object(t, response, http.StatusOK)
	}
	if got := read(); got["state"] != "unknown" || got["checked_at"] != nil || got["lag"] != nil {
		t.Errorf("before first check = %v, want an unknown monitor state", got)
	}

	local, replica = "000000000000000a", "000000000000000a"
	monitor.RunOnce(t.Context())
	if got := read(); got["state"] != "healthy" || got["checked_at"] != formatInstant(now) ||
		got["lag"] != float64(0) || got["max_lag"] != float64(5) {
		t.Errorf("healthy backup status = %v", got)
	}

	now = now.Add(time.Minute)
	local = "0000000000000014"
	monitor.RunOnce(t.Context())
	if got := read(); got["state"] != "failing" || got["checked_at"] != formatInstant(now) ||
		got["lag"] != float64(10) || got["consecutive_failures"] != float64(1) {
		t.Errorf("lagging backup status = %v", got)
	}

	now = now.Add(time.Minute)
	local = ""
	monitor.RunOnce(t.Context())
	if got := read(); got["state"] != "failing" || got["checked_at"] != formatInstant(now) ||
		got["lag"] != nil || got["consecutive_failures"] != float64(2) {
		t.Errorf("unobservable backup status = %v", got)
	}

	now = now.Add(time.Minute)
	local = replica
	monitor.RunOnce(t.Context())
	if got := read(); got["state"] != "healthy" || got["checked_at"] != formatInstant(now) ||
		got["lag"] != float64(0) || got["consecutive_failures"] != float64(0) {
		t.Errorf("recovered backup status = %v", got)
	}
	lastCheck := now
	now = now.Add(time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	monitor.RunOnce(ctx)
	if got := read(); got["state"] != "healthy" || got["checked_at"] != formatInstant(lastCheck) {
		t.Errorf("canceled check changed the backup status: %v", got)
	}
}
