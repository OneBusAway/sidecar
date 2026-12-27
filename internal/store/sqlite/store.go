// Package sqlite is the SQLite adapter for the alerts, regions, auth,
// alarms, push registration, surveys, ghost bus report, and region API
// key/service principal repositories. It maps generated sqlc rows to the
// domain types defined in internal/alerts, internal/regions, internal/auth,
// internal/alarms, internal/pushreg, internal/surveys, internal/ghostbus,
// and internal/apikey — nothing outside
// this package ever sees a gen.* struct, which is what lets a Postgres
// adapter satisfy the same interfaces later without touching any other
// package.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/apikey"
	"github.com/OneBusAway/sidecar/internal/auth"
	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/lease"
	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/migrations"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

// gooseConfigureOnce guards goose.SetBaseFS/goose.SetDialect, which mutate
// goose's own package-level globals rather than anything scoped to a *Store.
// Calling them from concurrent Migrate calls -- as parallel tests routinely
// do, each against its own database -- is a data race on those globals even
// though the migrations themselves target independent *sql.DB handles.
// goose.Up itself is not guarded here: it operates on the caller's own db
// and needs no serializing once the globals are set once.
var (
	gooseConfigureOnce sync.Once
	gooseConfigureErr  error
)

func configureGoose() error {
	gooseConfigureOnce.Do(func() {
		goose.SetBaseFS(migrations.FS)
		goose.SetLogger(goose.NopLogger())
		gooseConfigureErr = goose.SetDialect("sqlite3")
	})
	return gooseConfigureErr
}

// Store owns the database connection pool and hands out the five
// repositories: alerts, regions, auth, alarms, and push registrations. It
// is safe for concurrent use.
type Store struct {
	db *sql.DB
	// logger receives adapter-level warnings (a corrupt row that was
	// tolerated rather than failing a read). SetLogger threads the process
	// logger in; until then the default logger stands in.
	logger *slog.Logger
	q      *gen.Queries
}

// dsn builds the connection string every store handle uses, so a test that
// opens the database through its own driver registration gets the same
// pragmas and transaction mode as production. The parameters this design
// depends on:
//
//	_pragma=busy_timeout(5000)  block briefly rather than failing on a lock;
//	                            listed first so it is in effect before
//	                            journal_mode(WAL) is negotiated on connect
//	                            on any modernc.org/sqlite version honoring
//	                            _pragma order (v1.56.0 sorts it first anyway)
//	_pragma=journal_mode(WAL)   server reads and CLI writes coexist
//	_pragma=foreign_keys(ON)    SQLite disables FK enforcement by default,
//	                            without which ON DELETE CASCADE silently
//	                            does nothing
//	_txlock=immediate           every write transaction takes the lock at
//	                            BEGIN, so two read-modify-writes wait on
//	                            busy_timeout instead of the second failing
//	                            with SQLITE_BUSY_SNAPSHOT on its first write
//	                            (design spec surveys 2.6); ReadOnly
//	                            transactions are unaffected (modernc tx.go)
func dsn(path string) string {
	return path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_txlock=immediate"
}

// Open connects to the database at path with the parameters dsn documents.
// The file and its -wal and -shm siblings are owner-only (see ownerOnly).
func Open(path string) (*Store, error) {
	if err := ownerOnly(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", path, err)
	}
	return &Store{db: db, q: gen.New(db), logger: slog.Default()}, nil
}

// OpenReadOnly connects to an existing database without creating it, changing
// permissions or running migrations.
func OpenReadOnly(path string) (*Store, error) {
	uri, err := readOnlyDatabaseURL(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s read-only: %w", path, err)
	}
	return &Store{db: db, q: gen.New(db), logger: slog.Default()}, nil
}

func readOnlyDatabaseURL(path string) (string, error) {
	var uri url.URL
	if strings.HasPrefix(path, "file:") {
		parsed, err := url.Parse(path)
		if err != nil {
			return "", fmt.Errorf("sqlite: parse database path: %w", err)
		}
		uri = *parsed
	} else {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("sqlite: resolve database path: %w", err)
		}
		uri = url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(absolute), "/")}
	}
	query := uri.Query()
	query.Set("mode", "ro")
	query.Set("_pragma", "busy_timeout(5000)")
	uri.RawQuery = query.Encode()
	return uri.String(), nil
}

// dbFileMode is the mode of the database and its -wal and -shm files: they
// hold password hashes, session and API-key digests, OBA keys, push tokens,
// and rider data, so nothing but the owning user reads them.
const dbFileMode = 0o600

// ownerOnly makes path and its WAL-mode siblings owner-only before SQLite
// opens them (security audit SC-16). A missing database is created empty
// at dbFileMode -- SQLite creates -wal and -shm with the database file's
// own permissions, so they follow -- and files an older deployment left
// group- or world-readable are narrowed. Litestream, which runs as the
// same user (deploy/entrypoint.sh), is unaffected. Special names
// (":memory:", "file:" URIs) are left to SQLite.
func ownerOnly(path string) error {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, dbFileMode)
	switch {
	case err == nil:
		if closeErr := f.Close(); closeErr != nil {
			return fmt.Errorf("sqlite: create %s: %w", path, closeErr)
		}
	case errors.Is(err, fs.ErrNotExist):
		// The directory is missing: SQLite reports that itself, at the
		// first statement, exactly as before.
		return nil
	case !errors.Is(err, fs.ErrExist):
		return fmt.Errorf("sqlite: create %s: %w", path, err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, dbFileMode); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("sqlite: restrict %s: %w", p, err)
		}
	}
	return nil
}

// SetLogger routes the store's own log lines through logger, so adapter
// warnings share the process's structured handler instead of slog's global
// default. A nil logger keeps the current one.
func (s *Store) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

// Migrate runs the embedded goose migrations.
func (s *Store) Migrate() error {
	if err := configureGoose(); err != nil {
		return fmt.Errorf("sqlite: set dialect: %w", err)
	}
	if err := goose.Up(s.db, "."); err != nil {
		return fmt.Errorf("sqlite: migrate: %w", err)
	}
	return nil
}

// Close releases the underlying connection pool.
func (s *Store) Close() error {
	return s.db.Close()
}

// MigrationStatus describes one embedded migration's state, for
// `sidecar-admin migrate status`.
type MigrationStatus struct {
	Version int64
	Pending bool
}

// MigrationStatuses reports the state of every embedded migration, applied
// or pending, ordered by version.
//
// This builds its own goose.Provider scoped to s.db rather than going
// through the package-level goose.Status, whose backing Provider.Close would
// close s.db out from under every other Store method -- Provider is
// otherwise a plain read against s.db and needs no such cleanup here.
func (s *Store) MigrationStatuses(ctx context.Context) ([]MigrationStatus, error) {
	provider, err := goose.NewProvider(goose.DialectSQLite3, s.db, migrations.FS)
	if err != nil {
		return nil, fmt.Errorf("sqlite: migration status: new provider: %w", err)
	}

	statuses, err := provider.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlite: migration status: %w", err)
	}

	out := make([]MigrationStatus, len(statuses))
	for i, st := range statuses {
		out[i] = MigrationStatus{
			Version: st.Source.Version,
			Pending: st.State == goose.StatePending,
		}
	}
	return out, nil
}

// Alerts returns the alerts.Repository backed by this store.
func (s *Store) Alerts() alerts.Repository {
	return &alertRepo{db: s.db, q: s.q}
}

// Regions returns the regions.Repository backed by this store.
func (s *Store) Regions() regions.Repository {
	return &regionRepo{db: s.db, q: s.q}
}

// Auth returns the auth.Repository backed by this store.
func (s *Store) Auth() auth.Repository {
	return &authRepo{db: s.db, q: s.q}
}

// PushRegs returns the pushreg.Repository backed by this store.
func (s *Store) PushRegs() pushreg.Repository {
	return &pushRegRepo{db: s.db, q: s.q}
}

// Alarms returns the alarms.Repository backed by this store.
func (s *Store) Alarms() alarms.Repository {
	return &alarmRepo{db: s.db, q: s.q}
}

// LiveActivities returns the liveactivities.Repository backed by this store
// (spec §6).
func (s *Store) LiveActivities() liveactivities.Repository {
	return &liveActivityRepo{db: s.db, q: s.q, logger: s.logger}
}

// Surveys returns the surveys.Repository backed by this store.
func (s *Store) Surveys() surveys.Repository {
	return &surveyRepo{db: s.db, q: s.q}
}

// AlertPushes returns the alertpush.Repository backed by this store
// (spec §4, design spec §3).
func (s *Store) AlertPushes() alertpush.Repository {
	return &alertPushRepo{db: s.db, q: s.q}
}

// GhostBus returns the ghostbus.Repository backed by this store (spec §8).
func (s *Store) GhostBus() ghostbus.Repository {
	return &ghostBusRepo{db: s.db, q: s.q}
}

// Leases returns the lease.Repository the background-loop runner
// coordinates through (spec section 12).
func (s *Store) Leases() lease.Repository {
	return &leaseRepo{q: s.q}
}

// APIKeys returns the region API key and service principal repository.
func (s *Store) APIKeys() apikey.Repository {
	return &apiKeyRepo{db: s.db, q: s.q, logger: s.logger}
}

// isUniqueViolation reports whether err is modernc sqlite's UNIQUE
// constraint failure on the named "<table>.<column>" (the first column of
// the index for a composite one). Every adapter that maps a race-lost
// insert to a domain sentinel goes through here, so the driver's message
// format is matched in exactly one place.
func isUniqueViolation(err error, constraint string) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: "+constraint)
}

// unixToTime converts a stored epoch-seconds value to an absolute instant in
// UTC. Skipping .UTC() here would attach the machine's local zone to every
// value read from the database.
func unixToTime(n int64) time.Time {
	return time.Unix(n, 0).UTC()
}

// nullUnixToTime converts an optional epoch-seconds column to *time.Time.
func nullUnixToTime(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := unixToTime(n.Int64)
	return &t
}

// timeToNullUnix converts an optional instant to the NULLable column form.
func timeToNullUnix(t *time.Time) sql.NullInt64 {
	if t == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.Unix(), Valid: true}
}

// ---------------------------------------------------------------------------
// regions
// ---------------------------------------------------------------------------

type regionRepo struct {
	db *sql.DB
	q  *gen.Queries
}

// regionFromRow maps a stored row to the domain type. A half-null
// latitude/longitude pair maps to a nil Centroid rather than trusting the
// database trigger to have prevented it: a future Postgres adapter expresses
// the same invariant as a CHECK constraint, and both adapters must behave
// identically here regardless of which enforcement mechanism backs them.
func regionFromRow(r gen.Region) regions.Region {
	out := regions.Region{
		ID:              r.ID,
		Name:            r.RegionName,
		OBABaseURL:      r.ObaBaseUrl,
		SidecarBaseURL:  r.SidecarBaseUrl,
		Language:        r.Language,
		Active:          r.Active,
		DefaultAgencyID: r.DefaultAgencyID,
		Timezone:        r.Timezone,
		OBAAPIKey:       r.ObaApiKey,
	}
	if r.SyncedAt != 0 {
		out.DirectorySyncedAt = unixToTime(r.SyncedAt)
	}
	if r.Latitude.Valid && r.Longitude.Valid {
		out.Centroid = &regions.LatLon{Lat: r.Latitude.Float64, Lon: r.Longitude.Float64}
	}
	return out
}

func (r *regionRepo) Get(ctx context.Context, id int64) (regions.Region, error) {
	row, err := r.q.GetRegion(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return regions.Region{}, fmt.Errorf("sqlite: get region %d: %w", id, regions.ErrNotFound)
		}
		return regions.Region{}, fmt.Errorf("sqlite: get region %d: %w", id, err)
	}
	return regionFromRow(row), nil
}

func (r *regionRepo) List(ctx context.Context) ([]regions.Region, error) {
	rows, err := r.q.ListRegions(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list regions: %w", err)
	}
	out := make([]regions.Region, len(rows))
	for i, row := range rows {
		out[i] = regionFromRow(row)
	}
	return out, nil
}

// UpsertFromDirectory runs the whole batch in one write transaction: a
// per-row upsert with no enclosing transaction would let a mid-loop failure
// (e.g. SQLITE_BUSY past the busy_timeout) leave the table half-refreshed
// while Sync logs the refresh as failed -- an operator reading that log
// would believe nothing changed when rows are actually a mix of new and
// stale. Wrapping the loop makes it all-or-nothing.
func (r *regionRepo) UpsertFromDirectory(ctx context.Context, in []regions.Region, now time.Time) error {
	ts := now.Unix()

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: upsert regions: begin tx: %w", err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()

	q := r.q.WithTx(tx)
	for _, reg := range in {
		lat := sql.NullFloat64{}
		lon := sql.NullFloat64{}
		if reg.Centroid != nil {
			lat = sql.NullFloat64{Float64: reg.Centroid.Lat, Valid: true}
			lon = sql.NullFloat64{Float64: reg.Centroid.Lon, Valid: true}
		}
		if err := q.UpsertRegionFromDirectory(ctx, gen.UpsertRegionFromDirectoryParams{
			ID:             reg.ID,
			RegionName:     reg.Name,
			ObaBaseUrl:     reg.OBABaseURL,
			SidecarBaseUrl: reg.SidecarBaseURL,
			Language:       reg.Language,
			Active:         reg.Active,
			Latitude:       lat,
			Longitude:      lon,
			SyncedAt:       ts,
			CreatedAt:      ts,
			UpdatedAt:      ts,
		}); err != nil {
			return fmt.Errorf("sqlite: upsert region %d: %w", reg.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: upsert regions: commit: %w", err)
	}
	return nil
}

func validDefaultAgencyID(agencyID string) bool {
	return agencyID == "" || strings.TrimSpace(agencyID) != ""
}

func (r *regionRepo) SetLocalFields(ctx context.Context, id int64, in regions.LocalFields, now time.Time) error {
	// "" clears the default. Only whitespace would look set but match no agency.
	if !validDefaultAgencyID(in.DefaultAgencyID) {
		return fmt.Errorf("sqlite: set local fields for region %d: default agency id must not be whitespace only", id)
	}
	if err := r.q.SetRegionLocalFields(ctx, gen.SetRegionLocalFieldsParams{
		DefaultAgencyID: in.DefaultAgencyID,
		Timezone:        in.Timezone,
		ObaApiKey:       in.OBAAPIKey,
		UpdatedAt:       now.Unix(),
		ID:              id,
	}); err != nil {
		return fmt.Errorf("sqlite: set local fields for region %d: %w", id, err)
	}
	return nil
}

// PatchLocalFields reads, merges non-nil fields onto, and rewrites the region's
// locally-managed columns inside one immediate write transaction so concurrent
// disjoint patches serialize cleanly via _txlock=immediate instead of
// clobbering each other with a stale caller snapshot.
func (r *regionRepo) PatchLocalFields(ctx context.Context, id int64, patch regions.LocalFieldPatch, now time.Time) (regions.Region, error) {
	if patch.DefaultAgencyID != nil && !validDefaultAgencyID(*patch.DefaultAgencyID) {
		return regions.Region{}, fmt.Errorf("sqlite: patch local fields for region %d: default agency id must not be whitespace only", id)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return regions.Region{}, fmt.Errorf("sqlite: patch local fields for region %d: begin tx: %w", id, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()

	q := r.q.WithTx(tx)
	row, err := q.GetRegion(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return regions.Region{}, fmt.Errorf("sqlite: patch local fields for region %d: %w", id, regions.ErrNotFound)
		}
		return regions.Region{}, fmt.Errorf("sqlite: patch local fields for region %d: %w", id, err)
	}

	if patch.DefaultAgencyID != nil {
		row.DefaultAgencyID = *patch.DefaultAgencyID
	}
	if patch.Timezone != nil {
		row.Timezone = *patch.Timezone
	}
	if patch.OBAAPIKey != nil {
		row.ObaApiKey = *patch.OBAAPIKey
	}
	row.UpdatedAt = now.Unix()
	if err := q.SetRegionLocalFields(ctx, gen.SetRegionLocalFieldsParams{
		DefaultAgencyID: row.DefaultAgencyID,
		Timezone:        row.Timezone,
		ObaApiKey:       row.ObaApiKey,
		UpdatedAt:       row.UpdatedAt,
		ID:              id,
	}); err != nil {
		return regions.Region{}, fmt.Errorf("sqlite: patch local fields for region %d: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return regions.Region{}, fmt.Errorf("sqlite: patch local fields for region %d: commit: %w", id, err)
	}
	return regionFromRow(row), nil
}

// WriteHalfSetCentroidForTest deliberately writes an invalid half-set
// centroid to an existing row, exercising the regions_centroid_paired_update
// trigger. It bypasses the generated queries because no legitimate query can
// express this row -- which is exactly the property under test.
func (r *regionRepo) WriteHalfSetCentroidForTest(ctx context.Context, id int64) error {
	return r.updateCentroidForTest(ctx, id, 47.5, nil)
}

// WriteWholeCentroidForTest is WriteHalfSetCentroidForTest's control: the same
// statement with both coordinates, which the trigger has to let through.
func (r *regionRepo) WriteWholeCentroidForTest(ctx context.Context, id int64) error {
	return r.updateCentroidForTest(ctx, id, 47.5, -122.5)
}

func (r *regionRepo) updateCentroidForTest(ctx context.Context, id int64, lat, lon any) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE regions SET latitude = ?, longitude = ? WHERE id = ?`, lat, lon, id)
	return err
}

// InsertHalfSetCentroidForTest deliberately inserts a brand new row with a
// half-set centroid, exercising the regions_centroid_paired_insert trigger.
// UpsertFromDirectory always writes both coordinates or neither, so nothing
// in the normal write path ever fires that trigger; without this hook it
// would carry zero test coverage.
func (r *regionRepo) InsertHalfSetCentroidForTest(ctx context.Context, id int64) error {
	return r.insertCentroidForTest(ctx, id, 47.5, nil)
}

// InsertWholeCentroidForTest is InsertHalfSetCentroidForTest's control: the
// same statement with both coordinates, which the trigger has to let through.
func (r *regionRepo) InsertWholeCentroidForTest(ctx context.Context, id int64) error {
	return r.insertCentroidForTest(ctx, id, 47.5, -122.5)
}

func (r *regionRepo) insertCentroidForTest(ctx context.Context, id int64, lat, lon any) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO regions (id, region_name, oba_base_url, latitude, longitude, synced_at, created_at, updated_at)
		VALUES (?, 'Half-set insert', 'https://half-set.example/', ?, ?, 0, 0, 0)`,
		id, lat, lon)
	return err
}

// DeleteRegionForTest deletes a region row outright. regions.Repository has
// no Delete -- a directory sync only upserts, and production never removes a
// region -- so this exists solely to let the storetest suite prove
// region_api_keys' ON DELETE CASCADE is enforced.
func (r *regionRepo) DeleteRegionForTest(ctx context.Context, id int64) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM regions WHERE id = ?`, id)
	return err
}

// ---------------------------------------------------------------------------
// alerts
// ---------------------------------------------------------------------------

type alertRepo struct {
	db *sql.DB
	q  *gen.Queries
}

func alertFromRow(a gen.Alert) alerts.Alert {
	return alerts.Alert{
		ID:              a.ID,
		RegionID:        a.RegionID,
		AgencyID:        a.AgencyID,
		HeaderText:      a.HeaderText,
		DescriptionText: a.DescriptionText,
		URL:             a.Url,
		Cause:           a.Cause,
		Effect:          a.Effect,
		Severity:        a.SeverityLevel,
		StartTime:       unixToTime(a.StartTime),
		EndTime:         nullUnixToTime(a.EndTime),
		Published:       a.Published,
		IsTest:          a.IsTest,
		CreatedAt:       unixToTime(a.CreatedAt),
		UpdatedAt:       unixToTime(a.UpdatedAt),
	}
}

func translationFromRow(t gen.AlertTranslation) alerts.Translation {
	return alerts.Translation{
		Language:     t.Language,
		Field:        alerts.Field(t.Field),
		Text:         t.Text,
		SourceSHA256: t.SourceSha256,
		Status:       t.Status.String,
		TranslatedAt: nullUnixToTime(t.TranslatedAt),
	}
}

// validateAlertText holds the text checks Create and Update share, so the
// two cannot drift apart. Update runs it on the merged row.
//
// AgencyID is documented as pre-resolved by the caller (NewAlert), but that
// contract was enforced only by comment: the column is NOT NULL but not
// non-empty, so a caller that skips the resolve step (an HTTP admin API, a
// bulk importer) would silently store an alert no app can match by agency.
//
// HeaderText is the one piece of text riders cannot do without:
// alerts.BuildFeed passes it straight through to the feed's
// alert_header_text with no fallback, so an empty value ships a header-less
// alert.
//
// DescriptionText "" means no description. Only whitespace would look set but
// say nothing.
//
// Enforcing these here, rather than trusting every caller to have checked
// already, protects every caller of this Repository.
func validateAlertText(agencyID, header, description string) error {
	if strings.TrimSpace(agencyID) == "" {
		return alerts.Invalid(errors.New("agency id must not be empty"))
	}
	if strings.TrimSpace(header) == "" {
		return alerts.Invalid(errors.New("header text must not be empty"))
	}
	if description != "" && strings.TrimSpace(description) == "" {
		return alerts.Invalid(errors.New("description must not be whitespace only"))
	}
	return nil
}

func (r *alertRepo) Create(ctx context.Context, in alerts.NewAlert, now time.Time) (alerts.Alert, error) {
	if err := validateAlertText(in.AgencyID, in.HeaderText, in.DescriptionText); err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: create alert: %w", err)
	}
	if err := alerts.ValidateWindow(in.StartTime, in.EndTime, now); err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: create alert: %w", err)
	}

	ts := now.Unix()
	row, err := r.q.CreateAlert(ctx, gen.CreateAlertParams{
		RegionID:        in.RegionID,
		AgencyID:        in.AgencyID,
		HeaderText:      in.HeaderText,
		DescriptionText: in.DescriptionText,
		Url:             in.URL,
		Cause:           in.Cause,
		Effect:          in.Effect,
		SeverityLevel:   in.Severity,
		StartTime:       in.StartTime.Unix(),
		EndTime:         timeToNullUnix(in.EndTime),
		Published:       false,
		IsTest:          in.IsTest,
		CreatedAt:       ts,
		UpdatedAt:       ts,
	})
	if err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: create alert: %w", err)
	}
	return alertFromRow(row), nil
}

func (r *alertRepo) CopyAsDraft(ctx context.Context, regionID, alertID int64, now time.Time) (alerts.Alert, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: copy alert %d: begin tx: %w", alertID, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	drafts := alertRepo{q: r.q.WithTx(tx)}
	source, err := drafts.Get(ctx, alertID)
	if err != nil {
		return alerts.Alert{}, err
	}
	if source.RegionID != regionID {
		return alerts.Alert{}, alerts.ErrNotFound
	}
	draft, err := drafts.Create(ctx, alerts.NewAlert{
		RegionID: source.RegionID, AgencyID: source.AgencyID, HeaderText: source.HeaderText,
		DescriptionText: source.DescriptionText, URL: source.URL, Cause: source.Cause,
		Effect: source.Effect, Severity: source.Severity, StartTime: now, IsTest: source.IsTest,
	}, now)
	if err != nil {
		return alerts.Alert{}, err
	}
	for _, translation := range source.Translations {
		if source.TranslationStale(translation) {
			continue
		}
		if err := drafts.UpsertTranslation(ctx, draft.ID, translation, now); err != nil {
			return alerts.Alert{}, err
		}
		draft.Translations = append(draft.Translations, translation)
	}
	if err := tx.Commit(); err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: copy alert %d: commit: %w", alertID, err)
	}
	return draft, nil
}

func (r *alertRepo) Get(ctx context.Context, id int64) (alerts.Alert, error) {
	row, err := r.q.GetAlert(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return alerts.Alert{}, fmt.Errorf("sqlite: get alert %d: %w", id, alerts.ErrNotFound)
		}
		return alerts.Alert{}, fmt.Errorf("sqlite: get alert %d: %w", id, err)
	}
	a := alertFromRow(row)
	translations, err := r.q.ListAlertTranslations(ctx, id)
	if err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: list translations for alert %d: %w", id, err)
	}
	for _, t := range translations {
		a.Translations = append(a.Translations, translationFromRow(t))
	}
	return a, nil
}

// Update wraps its read-modify-write in a single write transaction: GetAlert
// and UpdateAlert with no enclosing transaction would let two concurrent
// edits both read the same pre-edit row, each merge only its own Patch
// field, and both write every column back -- silently discarding whichever
// edit wrote second. The Repository doc comment promises implementations are
// safe for concurrent use; this is what makes that true. Follows the same
// BeginTx/WithTx pattern Feed already uses for its own two-query
// consistency.
func (r *alertRepo) Update(ctx context.Context, id int64, p alerts.Patch, now time.Time) (alerts.Alert, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: begin tx: %w", id, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()

	q := r.q.WithTx(tx)

	current, err := q.GetAlert(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: %w", id, alerts.ErrNotFound)
		}
		return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: %w", id, err)
	}

	if p.AgencyID != nil {
		current.AgencyID = *p.AgencyID
	}
	if p.HeaderText != nil {
		current.HeaderText = *p.HeaderText
	}
	if p.DescriptionText != nil {
		current.DescriptionText = *p.DescriptionText
	}
	if p.URL != nil {
		current.Url = *p.URL
	}
	if p.Cause != nil {
		current.Cause = *p.Cause
	}
	if p.Effect != nil {
		current.Effect = *p.Effect
	}
	if p.Severity != nil {
		current.SeverityLevel = *p.Severity
	}
	if p.StartTime != nil {
		current.StartTime = p.StartTime.Unix()
	}
	if p.ClearEndTime {
		current.EndTime = sql.NullInt64{}
	} else if p.EndTime != nil {
		current.EndTime = sql.NullInt64{Int64: p.EndTime.Unix(), Valid: true}
	}
	if p.IsTest != nil {
		current.IsTest = *p.IsTest
	}

	// Checked on the merged row, not the patch: without this,
	// Patch{AgencyID: &""} would write agency_id = '', producing an
	// informed_entity{agency_id:""} in the feed that no OBA app matches, and
	// Patch{HeaderText: &""} would blank the header of an already-published
	// alert riders are reading right now.
	if err = validateAlertText(current.AgencyID, current.HeaderText, current.DescriptionText); err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: %w", id, err)
	}

	if err = alerts.ValidateWindow(unixToTime(current.StartTime), nullUnixToTime(current.EndTime), now); err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: %w", id, err)
	}

	row, err := q.UpdateAlert(ctx, gen.UpdateAlertParams{
		AgencyID:        current.AgencyID,
		HeaderText:      current.HeaderText,
		DescriptionText: current.DescriptionText,
		Url:             current.Url,
		Cause:           current.Cause,
		Effect:          current.Effect,
		SeverityLevel:   current.SeverityLevel,
		StartTime:       current.StartTime,
		EndTime:         current.EndTime,
		IsTest:          current.IsTest,
		UpdatedAt:       now.Unix(),
		ID:              id,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: %w", id, alerts.ErrNotFound)
		}
		return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: %w", id, err)
	}

	if err := tx.Commit(); err != nil {
		return alerts.Alert{}, fmt.Errorf("sqlite: update alert %d: commit: %w", id, err)
	}
	return alertFromRow(row), nil
}

func (r *alertRepo) SetPublished(ctx context.Context, id int64, published bool, now time.Time) error {
	if _, err := r.q.SetAlertPublished(ctx, gen.SetAlertPublishedParams{
		Published: published,
		UpdatedAt: now.Unix(),
		ID:        id,
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sqlite: set published for alert %d: %w", id, alerts.ErrNotFound)
		}
		return fmt.Errorf("sqlite: set published for alert %d: %w", id, err)
	}
	return nil
}

func (r *alertRepo) Delete(ctx context.Context, id int64) error {
	if _, err := r.q.DeleteAlert(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sqlite: delete alert %d: %w", id, alerts.ErrNotFound)
		}
		return fmt.Errorf("sqlite: delete alert %d: %w", id, err)
	}
	return nil
}

// List reads the alerts and, when asked, every listed alert's translations
// in the same read transaction, so an alert never appears with a
// translation set from a different instant than its own row.
func (r *alertRepo) List(ctx context.Context, f alerts.ListFilter) ([]alerts.Alert, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list alerts: begin tx: %w", err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)

	var rows []gen.Alert
	if f.RegionID == nil {
		rows, err = q.ListAlerts(ctx)
	} else {
		rows, err = q.ListAlertsByRegion(ctx, *f.RegionID)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: list alerts: %w", err)
	}
	out := make([]alerts.Alert, len(rows))
	for i, row := range rows {
		out[i] = alertFromRow(row)
	}
	if f.WithTranslations {
		var trows []gen.AlertTranslation
		if f.RegionID == nil {
			trows, err = q.ListAllAlertTranslations(ctx)
		} else {
			trows, err = q.ListRegionAlertTranslations(ctx, *f.RegionID)
		}
		if err != nil {
			return nil, fmt.Errorf("sqlite: list alert translations: %w", err)
		}
		byAlert := make(map[int64][]alerts.Translation, len(out))
		for _, t := range trows {
			byAlert[t.AlertID] = append(byAlert[t.AlertID], translationFromRow(t))
		}
		for i := range out {
			out[i].Translations = byAlert[out[i].ID]
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sqlite: list alerts: commit: %w", err)
	}
	return out, nil
}

// Feed returns published alerts for one region, newest first, capped at
// limit, with translations attached. The optional agency filter is applied
// before the limit. Both queries run inside a single read transaction:
// on separate pool connections a concurrent publish could shift
// the top-N set between the two queries, silently dropping translations from
// an alert in the response.
func (r *alertRepo) Feed(ctx context.Context, regionID int64, agencyID string, includeTest bool, limit int) ([]alerts.Alert, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("sqlite: feed: begin tx: %w", err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()

	q := r.q.WithTx(tx)
	agency := sql.NullString{String: agencyID, Valid: agencyID != ""}

	alertRows, err := q.FeedAlerts(ctx, gen.FeedAlertsParams{
		RegionID:    regionID,
		AgencyID:    agency,
		IncludeTest: includeTest,
		Limit:       int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: feed: alerts: %w", err)
	}

	translationRows, err := q.FeedTranslations(ctx, gen.FeedTranslationsParams{
		RegionID:    regionID,
		AgencyID:    agency,
		IncludeTest: includeTest,
		Limit:       int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: feed: translations: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sqlite: feed: commit: %w", err)
	}

	byAlert := make(map[int64][]alerts.Translation, len(translationRows))
	for _, t := range translationRows {
		byAlert[t.AlertID] = append(byAlert[t.AlertID], translationFromRow(t))
	}

	out := make([]alerts.Alert, len(alertRows))
	for i, row := range alertRows {
		a := alertFromRow(row)
		a.Translations = byAlert[a.ID]
		out[i] = a
	}
	return out, nil
}

// UpsertTranslation normalizes t.Language itself rather than trusting the
// caller to have done so: the schema's UNIQUE(alert_id, language, field) is
// case-sensitive, so a caller that forgot to normalize (or a future caller
// that never knew to) would insert "ES" alongside an existing "es" -- two
// live rows for one language that the feed would both emit.
func (r *alertRepo) UpsertTranslation(ctx context.Context, alertID int64, t alerts.Translation, now time.Time) error {
	return writeTranslation(ctx, r.q, alertID, t, now)
}

func (r *alertRepo) UpsertTranslations(ctx context.Context, alertID int64, fields []alerts.Translation, now time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin translation edit: %w", err)
	}
	//nolint:errcheck // after a successful commit the deferred rollback is a no-op
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)
	for _, field := range fields {
		if err := writeTranslation(ctx, q, alertID, field, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func writeTranslation(ctx context.Context, q *gen.Queries, alertID int64, t alerts.Translation, now time.Time) error {
	// A blank translation would go out in the feed as blank text.
	if strings.TrimSpace(t.Text) == "" {
		return fmt.Errorf("sqlite: upsert translation for alert %d: %s must not be empty", alertID, t.Field)
	}
	ts := now.Unix()
	if err := q.UpsertAlertTranslation(ctx, gen.UpsertAlertTranslationParams{
		AlertID:      alertID,
		Language:     alerts.NormalizeLanguage(t.Language),
		Field:        string(t.Field),
		Text:         t.Text,
		SourceSha256: t.SourceSHA256,
		Status:       sql.NullString{String: t.Status, Valid: t.Status != ""},
		TranslatedAt: timeToNullUnix(t.TranslatedAt),
		CreatedAt:    ts,
		UpdatedAt:    ts,
	}); err != nil {
		return fmt.Errorf("sqlite: upsert translation for alert %d: %w", alertID, err)
	}
	return nil
}

// DeleteTranslation removes every field row for one (alert, language) pair.
// It normalizes language itself for the same reason UpsertTranslation does:
// the schema's language column is case-sensitive, so an un-normalized
// caller-supplied tag would silently match zero rows against the normalized
// values UpsertTranslation actually wrote.
func (r *alertRepo) DeleteTranslation(ctx context.Context, alertID int64, language string) error {
	n, err := r.q.DeleteAlertTranslations(ctx, gen.DeleteAlertTranslationsParams{
		AlertID: alertID, Language: alerts.NormalizeLanguage(language),
	})
	if err != nil {
		return fmt.Errorf("sqlite: delete translations for alert %d: %w", alertID, err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: delete translations for alert %d: %w", alertID, alerts.ErrNotFound)
	}
	return nil
}

// readTx runs fn inside one read-only transaction so multi-query reads share a
// single database snapshot. On SQLite WAL, the snapshot is pinned on fn's
// first SELECT and held until fn returns.
func readTx[T any](ctx context.Context, db *sql.DB, q *gen.Queries, op string, fn func(*gen.Queries) (T, error)) (T, error) {
	var zero T
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return zero, fmt.Errorf("sqlite: %s: begin tx: %w", op, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	out, err := fn(q.WithTx(tx))
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, fmt.Errorf("sqlite: %s: commit: %w", op, err)
	}
	return out, nil
}

// readTxErr runs a side-effect-free callback inside one read-only transaction.
func readTxErr(ctx context.Context, db *sql.DB, q *gen.Queries, op string, fn func(*gen.Queries) error) error {
	_, err := readTx(ctx, db, q, op, func(txQ *gen.Queries) (struct{}, error) {
		return struct{}{}, fn(txQ)
	})
	return err
}
