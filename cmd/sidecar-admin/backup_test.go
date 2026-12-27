package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBackupCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable")
	}
	executable := filepath.Join(t.TempDir(), "litestream")
	script := `#!/bin/sh
case "$1" in
status) printf '%s' "$SIDECAR_TEST_LOCAL_STATUS" ;;
ltx)
  test "$4" = '-json' && test "$5" = '-level=all' || exit 2
  if [ -n "$SIDECAR_TEST_REMOTE_FAILURE" ]; then
    printf 'internal command details' >&2
    exit 1
  fi
  printf '%s' "$SIDECAR_TEST_REPLICA_FILES" ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, local, replica, wantOutput, wantError string
		remoteFailure                               bool
	}{
		{
			name:       "compacted replica remains caught up when level zero is empty",
			local:      `[{"status":"ok","local_txid":"000000000000000a"}]`,
			replica:    `[{"level":9,"max_txid":"000000000000000a"},{"level":1,"max_txid":"0000000000000008"}]`,
			wantOutput: "local_txid=000000000000000a replica_txid=000000000000000a lag=0",
		},
		{
			name:       "late replica fails the check",
			local:      `[{"status":"ok","local_txid":"0000000000000010"}]`,
			replica:    `[{"level":0,"max_txid":"0000000000000007"}]`,
			wantOutput: "local_txid=0000000000000010 replica_txid=0000000000000007 lag=9",
			wantError:  "replica lag 9 exceeds 5",
		},
		{
			name:       "replica catches up between reads",
			local:      `[{"status":"ok","local_txid":"000000000000000f"}]`,
			replica:    `[{"level":0,"max_txid":"0000000000000010"}]`,
			wantOutput: "local_txid=000000000000000f replica_txid=0000000000000010 lag=0",
		},
		{
			name:      "empty replica is unhealthy",
			local:     `[{"status":"ok","local_txid":"000000000000000a"}]`,
			replica:   `[]`,
			wantError: "replica has no LTX files",
		},
		{
			name:      "uninitialized local position is unavailable",
			local:     `[{"status":"not initialized","local_txid":"-"}]`,
			wantError: "local replication position is unavailable",
		},
		{
			name:          "remote list failure is unhealthy",
			local:         `[{"status":"ok","local_txid":"000000000000000a"}]`,
			remoteFailure: true,
			wantError:     "read replica LTX files",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SIDECAR_TEST_LOCAL_STATUS", tc.local)
			t.Setenv("SIDECAR_TEST_REPLICA_FILES", tc.replica)
			t.Setenv("SIDECAR_TEST_REMOTE_FAILURE", "")
			if tc.remoteFailure {
				t.Setenv("SIDECAR_TEST_REMOTE_FAILURE", "1")
			}
			dbPath := filepath.Join(t.TempDir(), "sidecar.db")
			var stdout, stderr bytes.Buffer
			args := []string{"--db", dbPath, "backup", "check", "--litestream", executable}
			err := run(strings.NewReader(""), &stdout, &stderr, args)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Errorf("backup check returned %v, want %q", err, tc.wantError)
			}
			if got := strings.TrimSpace(stdout.String()); got != tc.wantOutput {
				t.Errorf("stdout = %q, want %q", got, tc.wantOutput)
			}
			if err != nil && strings.Contains(err.Error(), "internal command details") {
				t.Errorf("backup check included subprocess diagnostics: %v", err)
			}
			stdout.Reset()
			jsonErr := run(strings.NewReader(""), &stdout, &stderr, append(args, "--format", "json"))
			if fmt.Sprint(jsonErr) != fmt.Sprint(err) {
				t.Errorf("JSON run returned %v, want the text run's result %v", jsonErr, err)
			}
			var result struct {
				Healthy     bool    `json:"healthy"`
				MaxLag      uint64  `json:"max_lag"`
				LocalTXID   *string `json:"local_txid"`
				ReplicaTXID *string `json:"replica_txid"`
				Lag         *uint64 `json:"lag"`
			}
			if decodeErr := json.Unmarshal(stdout.Bytes(), &result); decodeErr != nil {
				t.Fatalf("decode JSON output %q: %v", stdout.String(), decodeErr)
			}
			if result.Healthy != (tc.wantError == "") || result.MaxLag != 5 {
				t.Errorf("health status = %t and max lag = %d", result.Healthy, result.MaxLag)
			}
			if tc.wantOutput == "" {
				if result.LocalTXID != nil || result.ReplicaTXID != nil || result.Lag != nil {
					t.Errorf("read failure produced positions: %s", stdout.String())
				}
			} else if result.LocalTXID == nil || result.ReplicaTXID == nil || result.Lag == nil {
				t.Errorf("JSON is missing position fields: %s", stdout.String())
			} else if got := fmt.Sprintf("local_txid=%s replica_txid=%s lag=%d", *result.LocalTXID, *result.ReplicaTXID, *result.Lag); got != tc.wantOutput {
				t.Errorf("JSON positions = %q, want %q", got, tc.wantOutput)
			}
			if _, statErr := os.Stat(dbPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("read-only check created the database, stat returned %v", statErr)
			}
		})
	}
}

func TestBackupCheckRequiresAbsoluteExecutable(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	err := run(strings.NewReader(""), &stdout, &stderr, []string{
		"--db", filepath.Join(t.TempDir(), "sidecar.db"), "backup", "check", "--litestream", "litestream",
	})
	if err == nil || !strings.Contains(err.Error(), "absolute Litestream executable path") {
		t.Fatalf("backup check returned %v, want absolute path requirement", err)
	}
}
