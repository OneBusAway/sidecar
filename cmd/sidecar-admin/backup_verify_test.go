package main

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupVerify(t *testing.T) {
	t.Parallel()
	original, store := newDB(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(original), "restored backup #1.db")
	if err := os.Rename(original, path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mode, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	out, _, err := cli(t, path, "backup", "verify")
	if err != nil {
		t.Fatalf("backup verify: %v", err)
	}
	if !strings.HasPrefix(out, "schema_version=") || !strings.Contains(out, "integrity=ok foreign_keys=ok") {
		t.Errorf("verification output = %q", out)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	modeAfter, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || modeAfter.Mode() != mode.Mode() {
		t.Error("verification modified the database or its permissions")
	}
}

func TestBackupVerifyDoesNotCreateMissingDatabase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.db")
	cliErrContains(t, path, "backup verify", "backup", "verify")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing database was created: %v", err)
	}
}

func TestBackupVerifyRejectsBrokenReferences(t *testing.T) {
	t.Parallel()
	path, _ := newDB(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// A restored file may contain an orphan left by an offline import.
	_, err = db.ExecContext(t.Context(), `INSERT INTO studies (region_id, name, created_at, updated_at)
VALUES (-1, 'orphan', 0, 0)`)
	if err != nil {
		t.Fatal(err)
	}

	out, _, err := cli(t, path, "backup", "verify")
	if err == nil || !strings.Contains(err.Error(), `"studies" references a missing row in "regions"`) {
		t.Errorf("backup verify = (%q, %v), want a foreign key error", out, err)
	}
	if out != "" {
		t.Errorf("failed verification printed a success result: %q", out)
	}
}

func TestBackupVerifyRejectsNonSidecarFiles(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	textPath := filepath.Join(folder, "bad.db")
	if err := os.WriteFile(textPath, []byte("incomplete database copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	cliErrContains(t, textPath, "SQLite integrity check", "backup", "verify")

	emptyPath := filepath.Join(folder, "empty.db")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cliErrContains(t, emptyPath, "read Sidecar schema version", "backup", "verify")
}
