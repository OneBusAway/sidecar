package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// VerifyBackup checks an existing restored SQLite file and returns its
// recorded migration version. The read-only connection bypasses Open's
// creation, permission changes and WAL configuration.
func VerifyBackup(ctx context.Context, path string) (int64, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return 0, fmt.Errorf("resolve database path: %w", err)
	}
	uri := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return 0, fmt.Errorf("open restored database: %w", err)
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, fmt.Errorf("read restored database: %w", err)
	}
	//nolint:errcheck // releasing a read transaction has no changes to undo
	defer func() { _ = tx.Rollback() }()
	if err := checkBackupIntegrity(ctx, tx); err != nil {
		return 0, err
	}
	return backupSchemaVersion(ctx, tx)
}

func checkBackupIntegrity(ctx context.Context, tx *sql.Tx) error {
	var result string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		return fmt.Errorf("SQLite integrity check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("SQLite integrity check: %s", result)
	}
	// SQLite's integrity_check does not check foreign key constraints.
	var table, parent string
	err := tx.QueryRowContext(ctx, `SELECT "table", parent FROM pragma_foreign_key_check LIMIT 1`).Scan(&table, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("SQLite foreign key check: %w", err)
	}
	return fmt.Errorf("SQLite foreign key check: %q references a missing row in %q", table, parent)
}

func backupSchemaVersion(ctx context.Context, tx *sql.Tx) (int64, error) {
	var version int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0)
FROM goose_db_version
WHERE is_applied = 1
  AND (SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name IN ('regions', 'alerts')) = 2`).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("read Sidecar schema version: %w", err)
	}
	if version == 0 {
		return 0, errors.New("no applied Sidecar schema version")
	}
	return version, nil
}
