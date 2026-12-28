package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/backup"
)

func baseCheckOptions(t *testing.T, runner backup.CommandRunner) backup.CheckOptions {
	t.Helper()
	dir := t.TempDir()
	return backup.CheckOptions{
		DBPath:         filepath.Join(dir, "sidecar.db"),
		LitestreamPath: filepath.Join(dir, "litestream"),
		ConfigPath:     filepath.Join(dir, "litestream.yml"),
		MaxLag:         backup.DefaultMaxLag,
		Timeout:        backup.DefaultTimeout,
		RunCommand:     runner,
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		statusJSON       string
		statusErr        error
		ltxJSON          string
		ltxErr           error
		maxLag           uint64
		wantLocal        uint64
		wantReplica      uint64
		wantLag          uint64
		wantHasPositions bool
		wantErr          string
	}{
		{
			name:             "successful check across compacted levels",
			statusJSON:       `[{"status":"ok","local_txid":"000000000000000a"}]`,
			ltxJSON:          `[{"level":9,"max_txid":"000000000000000a"},{"level":1,"max_txid":"0000000000000008"}]`,
			maxLag:           backup.DefaultMaxLag,
			wantLocal:        0xa,
			wantReplica:      0xa,
			wantLag:          0,
			wantHasPositions: true,
		},
		{
			name:             "lag at exact threshold succeeds",
			statusJSON:       `[{"status":"ok","local_txid":"000000000000000f"}]`,
			ltxJSON:          `[{"level":0,"max_txid":"000000000000000a"}]`,
			maxLag:           5,
			wantLocal:        0xf,
			wantReplica:      0xa,
			wantLag:          5,
			wantHasPositions: true,
		},
		{
			name:             "replica advances past local between reads",
			statusJSON:       `[{"status":"ok","local_txid":"000000000000000f"}]`,
			ltxJSON:          `[{"level":0,"max_txid":"0000000000000010"}]`,
			maxLag:           backup.DefaultMaxLag,
			wantLocal:        0xf,
			wantReplica:      0x10,
			wantLag:          0,
			wantHasPositions: true,
		},
		{
			name:             "lag exceeding threshold returns positions and error",
			statusJSON:       `[{"status":"ok","local_txid":"0000000000000010"}]`,
			ltxJSON:          `[{"level":0,"max_txid":"0000000000000007"}]`,
			maxLag:           5,
			wantLocal:        0x10,
			wantReplica:      0x7,
			wantLag:          9,
			wantHasPositions: true,
			wantErr:          "replica lag 9 exceeds 5",
		},
		{
			name:      "status command failure",
			statusErr: errors.New("exit status 1"),
			maxLag:    backup.DefaultMaxLag,
			wantErr:   "read local replication status: exit status 1",
		},
		{
			name:       "ltx command failure",
			statusJSON: `[{"status":"ok","local_txid":"000000000000000a"}]`,
			ltxErr:     errors.New("exit status 1"),
			maxLag:     backup.DefaultMaxLag,
			wantErr:    "read replica LTX files: exit status 1",
		},
		{
			name:       "malformed status JSON",
			statusJSON: `{not json`,
			maxLag:     backup.DefaultMaxLag,
			wantErr:    "read local replication status: invalid Litestream JSON output",
		},
		{
			name:       "malformed ltx JSON",
			statusJSON: `[{"status":"ok","local_txid":"000000000000000a"}]`,
			ltxJSON:    `not-json`,
			maxLag:     backup.DefaultMaxLag,
			wantErr:    "read replica LTX files: invalid Litestream JSON output",
		},
		{
			name:       "uninitialized local status",
			statusJSON: `[{"status":"not initialized","local_txid":"-"}]`,
			maxLag:     backup.DefaultMaxLag,
			wantErr:    "local replication position is unavailable",
		},
		{
			name:       "zero local txid rejected",
			statusJSON: `[{"status":"ok","local_txid":"0000000000000000"}]`,
			maxLag:     backup.DefaultMaxLag,
			wantErr:    "local replication position: invalid Litestream transaction ID",
		},
		{
			name:       "empty replica LTX list",
			statusJSON: `[{"status":"ok","local_txid":"000000000000000a"}]`,
			ltxJSON:    `[]`,
			maxLag:     backup.DefaultMaxLag,
			wantErr:    "replica has no LTX files",
		},
		{
			name:       "invalid replica txid",
			statusJSON: `[{"status":"ok","local_txid":"000000000000000a"}]`,
			ltxJSON:    `[{"level":0,"max_txid":"zzzz"}]`,
			maxLag:     backup.DefaultMaxLag,
			wantErr:    "replica LTX file: invalid Litestream transaction ID",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := baseCheckOptions(t, func(_ context.Context, _, _ string, args ...string) ([]byte, error) {
				if len(args) == 0 {
					return nil, errors.New("missing args")
				}
				switch args[0] {
				case "status":
					if tc.statusErr != nil {
						return nil, tc.statusErr
					}
					return []byte(tc.statusJSON), nil
				case "ltx":
					if tc.ltxErr != nil {
						return nil, tc.ltxErr
					}
					return []byte(tc.ltxJSON), nil
				default:
					return nil, errors.New("unexpected command")
				}
			})
			opts.MaxLag = tc.maxLag

			res, err := backup.Check(context.Background(), opts)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("Check() unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Check() error = %v, want substring %q", err, tc.wantErr)
			}
			if res.HasPositions != tc.wantHasPositions {
				t.Errorf("HasPositions = %v, want %v", res.HasPositions, tc.wantHasPositions)
			}
			if res.HasPositions {
				if res.LocalTXID != tc.wantLocal || res.ReplicaTXID != tc.wantReplica || res.Lag != tc.wantLag {
					t.Errorf("Result = %+v, want local=%x replica=%x lag=%d", res, tc.wantLocal, tc.wantReplica, tc.wantLag)
				}
			}
		})
	}
}

func TestCheckValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		mutate  func(*backup.CheckOptions)
		wantErr string
	}{
		{
			name:    "relative executable path rejected",
			mutate:  func(o *backup.CheckOptions) { o.LitestreamPath = "litestream" },
			wantErr: "absolute Litestream executable path",
		},
		{
			name:    "empty config path rejected",
			mutate:  func(o *backup.CheckOptions) { o.ConfigPath = "" },
			wantErr: "configuration file and a positive timeout",
		},
		{
			name:    "dash config path rejected",
			mutate:  func(o *backup.CheckOptions) { o.ConfigPath = "-" },
			wantErr: "configuration file and a positive timeout",
		},
		{
			name:    "non-positive timeout rejected",
			mutate:  func(o *backup.CheckOptions) { o.Timeout = 0 },
			wantErr: "configuration file and a positive timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := baseCheckOptions(t, nil)
			tc.mutate(&opts)
			_, err := backup.Check(context.Background(), opts)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Check() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestCheckTimeout(t *testing.T) {
	t.Parallel()

	opts := baseCheckOptions(t, func(ctx context.Context, _, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	opts.Timeout = 20 * time.Millisecond

	_, err := backup.Check(context.Background(), opts)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Check() error = %v, want context.DeadlineExceeded", err)
	}
}

func TestCheckSubprocessSafeguards(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable")
	}

	executable := filepath.Join(t.TempDir(), "litestream")
	script := `#!/bin/sh
case "$1" in
status)
  if [ "$SIDECAR_TEST_MODE" = "timeout" ]; then
    exec sleep 5
  fi
  if [ "$SIDECAR_TEST_MODE" = "env" ]; then
    test "$SIDECAR_BACKUP_PATH" = "sidecar" || exit 3
    test "$SIDECAR_BACKUP_REGION" = "auto" || exit 4
    test "$SIDECAR_BACKUP_RETENTION" = "168h" || exit 5
    test -n "$SIDECAR_DB" || exit 6
  fi
  printf '[{"status":"ok","local_txid":"000000000000000a"}]'
  ;;
ltx)
  if [ "$SIDECAR_TEST_MODE" = "stderr" ]; then
    printf 'secret-bucket-credential-detail' >&2
    exit 1
  fi
  if [ "$SIDECAR_TEST_MODE" = "oversize" ]; then
    dd if=/dev/zero bs=1048576 count=9 2>/dev/null | tr '\0' 'a'
    exit 0
  fi
  printf '[{"level":0,"max_txid":"000000000000000a"}]'
  ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("default env vars injected without creating db", func(t *testing.T) {
		t.Setenv("SIDECAR_TEST_MODE", "env")
		t.Setenv("SIDECAR_BACKUP_PATH", "")
		t.Setenv("SIDECAR_BACKUP_REGION", "")
		t.Setenv("SIDECAR_BACKUP_RETENTION", "")
		dbPath := filepath.Join(t.TempDir(), "sidecar.db")
		res, err := backup.Check(context.Background(), backup.CheckOptions{
			DBPath:         dbPath,
			LitestreamPath: executable,
			ConfigPath:     "/etc/litestream.yml",
			MaxLag:         backup.DefaultMaxLag,
			Timeout:        5 * time.Second,
		})
		if err != nil {
			t.Fatalf("Check() error = %v", err)
		}
		if res.Lag != 0 || res.LocalTXID != 0xa {
			t.Fatalf("Check() result = %+v", res)
		}
		if _, statErr := os.Stat(dbPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("read-only Check created db file: stat=%v", statErr)
		}
	})

	t.Run("subprocess stderr is never leaked into error", func(t *testing.T) {
		t.Setenv("SIDECAR_TEST_MODE", "stderr")
		_, err := backup.Check(context.Background(), backup.CheckOptions{
			DBPath:         filepath.Join(t.TempDir(), "sidecar.db"),
			LitestreamPath: executable,
			ConfigPath:     "/etc/litestream.yml",
			MaxLag:         backup.DefaultMaxLag,
			Timeout:        5 * time.Second,
		})
		if err == nil {
			t.Fatal("Check() returned nil, want error")
		}
		if strings.Contains(err.Error(), "secret-bucket-credential-detail") {
			t.Fatalf("Check() leaked subprocess stderr: %v", err)
		}
	})

	t.Run("stdout exceeding 8 MiB is rejected", func(t *testing.T) {
		t.Setenv("SIDECAR_TEST_MODE", "oversize")
		_, err := backup.Check(context.Background(), backup.CheckOptions{
			DBPath:         filepath.Join(t.TempDir(), "sidecar.db"),
			LitestreamPath: executable,
			ConfigPath:     "/etc/litestream.yml",
			MaxLag:         backup.DefaultMaxLag,
			Timeout:        5 * time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "exceeds 8 MiB") {
			t.Fatalf("Check() error = %v, want output size limit error", err)
		}
	})

	t.Run("subprocess timeout returns DeadlineExceeded", func(t *testing.T) {
		t.Setenv("SIDECAR_TEST_MODE", "timeout")
		_, err := backup.Check(context.Background(), backup.CheckOptions{
			DBPath:         filepath.Join(t.TempDir(), "sidecar.db"),
			LitestreamPath: executable,
			ConfigPath:     "/etc/litestream.yml",
			MaxLag:         backup.DefaultMaxLag,
			Timeout:        100 * time.Millisecond,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Check() error = %v, want DeadlineExceeded", err)
		}
	})
}
