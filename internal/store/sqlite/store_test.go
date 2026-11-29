package sqlite_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/apikey"
	"github.com/OneBusAway/sidecar/internal/auth"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/gateway"
	"github.com/OneBusAway/sidecar/internal/lease"
	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/migrations"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
	"github.com/OneBusAway/sidecar/internal/store/storetest"
	"github.com/OneBusAway/sidecar/internal/surveys"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

func TestOpenMigrateAndRoundTrip(t *testing.T) {
	t.Parallel()

	store := sqlitetest.Open(t)

	ctx := context.Background()
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{
		ID: 1, Name: "Puget Sound", OBABaseURL: "https://api.example.org/", Active: true,
	}}, now); err != nil {
		t.Fatalf("UpsertFromDirectory: %v", err)
	}

	got, getErr := store.Regions().Get(ctx, 1)
	if getErr != nil {
		t.Fatalf("Get: %v", getErr)
	}
	if got.Name != "Puget Sound" {
		t.Errorf("Name = %q, want Puget Sound", got.Name)
	}

	if _, err := store.Regions().Get(ctx, 999); !errors.Is(err, regions.ErrNotFound) {
		t.Errorf("Get(999) error = %v, want regions.ErrNotFound", err)
	}
	if _, err := store.Alerts().Get(ctx, 999); !errors.Is(err, alerts.ErrNotFound) {
		t.Errorf("Get(999) error = %v, want alerts.ErrNotFound", err)
	}
}

// TestMigrateCreatesAuthTables checks that migrating creates the users and
// sessions tables. It opens its own *sql.DB on the path OpenAt returns
// rather than going through store.Regions()/store.Alerts(): this test file
// is package sqlite_test (external), so it cannot reach the Store's
// unexported db field, and Store intentionally has no public DB() accessor.
// It also checks that the sessions indexes exist.
func TestMigrateCreatesAuthTables(t *testing.T) {
	t.Parallel()

	path, _ := sqlitetest.OpenAt(t)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	for _, obj := range []struct{ kind, name string }{
		{"table", "users"},
		{"table", "sessions"},
		{"index", "sessions_user_idx"},
		{"index", "sessions_expires_idx"},
	} {
		var n int
		err := db.QueryRowContext(ctx,
			"SELECT count(*) FROM sqlite_master WHERE type=? AND name=?", obj.kind, obj.name).Scan(&n)
		if err != nil || n != 1 {
			t.Fatalf("%s %s missing after migrate (err=%v)", obj.kind, obj.name, err)
		}
	}
}

// TestMigrateDeclaresTimeColumnsAsInteger pins the declared type of every
// column the migrations use to hold a time value -- epoch seconds everywhere
// except alarms.service_date, which is epoch milliseconds. All of them are
// INTEGER, never DATETIME or TEXT.
//
// Nothing else in the suite can hold this: SQLite's dynamic typing round-trips
// an int64 unchanged through a TEXT- or DATETIME-declared column, so every
// storetest conformance suite stays green against a mis-declared schema and
// cannot be the check. Reading the declared types back out of the catalog is
// the only assertion that bites, and it is engine-specific, which is why it
// lives here rather than in storetest.
//
// Every table in the schema is listed. A new table with a time column and no
// entry here is unpinned, so add it when you add the migration.
func TestMigrateDeclaresTimeColumnsAsInteger(t *testing.T) {
	t.Parallel()

	path, _ := sqlitetest.OpenAt(t)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	wantIntegerColumns := map[string][]string{
		"regions":             {"synced_at", "created_at", "updated_at"},
		"alerts":              {"start_time", "end_time", "created_at", "updated_at"},
		"alert_translations":  {"created_at", "updated_at"},
		"users":               {"created_at", "updated_at"},
		"sessions":            {"created_at", "expires_at"},
		"push_registrations":  {"last_seen_at", "created_at", "updated_at"},
		"alarms":              {"service_date", "created_at", "updated_at"},
		"live_activities":     {"service_date", "last_pushed_at", "expires_at", "created_at", "updated_at"},
		"studies":             {"created_at", "updated_at"},
		"surveys":             {"start_time", "end_time", "created_at", "updated_at"},
		"survey_questions":    {"created_at", "updated_at"},
		"survey_responses":    {"created_at", "updated_at"},
		"alert_pushes":        {"started_at", "completed_at", "created_at", "updated_at"},
		"alert_push_failures": {"created_at"},
	}
	for table, columns := range wantIntegerColumns {
		types, err := columnTypes(ctx, db, table)
		if err != nil {
			t.Fatalf("PRAGMA table_info(%s): %v", table, err)
		}
		for _, column := range columns {
			got, ok := types[column]
			if !ok {
				t.Errorf("%s.%s missing after migrate", table, column)
				continue
			}
			if got != "INTEGER" {
				t.Errorf("%s.%s declared type = %q, want INTEGER (never DATETIME/TEXT)", table, column, got)
			}
		}
	}
}

// columnTypes returns each column's declared type for one table, as SQLite
// recorded it at CREATE TABLE time.
func columnTypes(ctx context.Context, db *sql.DB, table string) (map[string]string, error) {
	// PRAGMA does not accept a bound parameter for the table name; the values
	// here are test-local literals, not input.
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var (
			cid        int
			name       string
			declType   string
			notNull    int
			defaultVal sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &declType, &notNull, &defaultVal, &primaryKey); err != nil {
			return nil, err
		}
		out[name] = declType
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// TestMigrateClearsDefaultUTCTimezone pins migration 14 against data that
// predates it: a stored 'UTC' cannot be told apart from the old column
// default, so it becomes an empty string (not configured), while a zone an
// operator chose is left alone. Down puts the default back. It drives goose
// through a Provider rather than Store.Migrate, because it has to stop at
// version 13 to seed rows, and a Provider leaves goose's package globals
// untouched for the tests running in parallel.
func TestMigrateClearsDefaultUTCTimezone(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db, p := openMigrationProvider(t)
	if _, err := p.UpTo(ctx, 13); err != nil {
		t.Fatalf("UpTo(13): %v", err)
	}
	seedPreMigrationZones(t, db)

	if _, err := p.UpTo(ctx, 14); err != nil {
		t.Fatalf("UpTo(14): %v", err)
	}
	// Region 1's UTC was the unconfigured default; region 2's zone was chosen
	// by an operator and must survive.
	assertRegionZones(t, "after up", db, map[int64]string{1: "", 2: "America/Los_Angeles"})

	if _, err := p.DownTo(ctx, 13); err != nil {
		t.Fatalf("DownTo(13): %v", err)
	}
	assertRegionZones(t, "after down", db, map[int64]string{1: "UTC", 2: "America/Los_Angeles"})
}

// openMigrationProvider opens a fresh, unmigrated database and a goose
// Provider over the embedded migrations.
func openMigrationProvider(t *testing.T) (*sql.DB, *goose.Provider) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "migrate.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectSQLite3, db, migrations.FS)
	if err != nil {
		t.Fatalf("goose.NewProvider: %v", err)
	}
	return db, p
}

// seedPreMigrationZones writes one region on the old 'UTC' default and one
// with a configured zone, straight into a version-13 schema.
func seedPreMigrationZones(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `INSERT INTO regions
		(id, region_name, oba_base_url, timezone, synced_at, created_at, updated_at)
		VALUES (1, 'Tampa Bay', 'https://a.example.org/', 'UTC', 0, 0, 0),
		       (2, 'Puget Sound', 'https://b.example.org/', 'America/Los_Angeles', 0, 0, 0)`); err != nil {
		t.Fatalf("seed regions: %v", err)
	}
}

// assertRegionZones checks every region in want has exactly that stored
// timezone. stage names the migration step in the failure message.
func assertRegionZones(t *testing.T, stage string, db *sql.DB, want map[int64]string) {
	t.Helper()
	for id, wantZone := range want {
		var got string
		if err := db.QueryRowContext(context.Background(),
			"SELECT timezone FROM regions WHERE id = ?", id).Scan(&got); err != nil {
			t.Fatalf("%s: read region %d timezone: %v", stage, id, err)
		}
		if got != wantZone {
			t.Errorf("%s: region %d timezone = %q, want %q", stage, id, got, wantZone)
		}
	}
}

// TestMigrateClearsBlankText pins migrations 15, 16 and 17: a value that is
// only whitespace becomes "", while "" and any value with a non-space
// character are left as they were. 15 and 16 clear ASCII whitespace; 17 also
// clears the Unicode spaces strings.TrimSpace strips, and deletes any alert
// translation whose text is blank. Down changes nothing.
func TestMigrateClearsBlankText(t *testing.T) {
	t.Parallel()

	type textCase struct{ stored, want string }
	asciiCases := []textCase{
		{" \t", ""},
		{"\n", ""},
		{"\n\v\f\r ", ""},
		{"", ""},
		{"40", "40"},
		{" 40 ", " 40 "},
	}
	unicodeCases := []textCase{
		{"\u00a0", ""},
		{"\u0085", ""},
		{"\u3000 \t", ""},
		{allSpaces(), ""},
		{"\u00a0x\u00a0", "\u00a0x\u00a0"},
		{"\u200b", "\u200b"},
		{"", ""},
	}
	translationCases := []textCase{
		{"", "(deleted)"},
		{" \t", "(deleted)"},
		{"\n\v\f\r ", "(deleted)"},
		{"\u00a0", "(deleted)"},
		{allSpaces(), "(deleted)"},
		{"hola", "hola"},
		{" hola ", " hola "},
		{"\u200b", "\u200b"},
	}
	const (
		regionSeed = `INSERT INTO regions
			(id, region_name, oba_base_url, default_agency_id, synced_at, created_at, updated_at)
			VALUES (?, 'R', 'https://a.example.org/', ?, 0, 0, 0)`
		regionRead  = "SELECT default_agency_id FROM regions WHERE id = ?"
		regionSetup = `INSERT INTO regions (id, region_name, oba_base_url, synced_at, created_at, updated_at)
			VALUES (1, 'R', 'https://a.example.org/', 0, 0, 0)`
		alertSeed = `INSERT INTO alerts
			(id, region_id, agency_id, header_text, description_text, start_time, created_at, updated_at)
			VALUES (?, 1, '40', 'h', ?, 0, 0, 0)`
		alertRead = "SELECT description_text FROM alerts WHERE id = ?"
		// The alert the translations hang off; each row gets its own
		// language so the (alert, language, field) key stays unique.
		translationSetup = regionSetup + `;
			INSERT INTO alerts
			(id, region_id, agency_id, header_text, description_text, start_time, created_at, updated_at)
			VALUES (1, 1, '40', 'h', '', 0, 0, 0)`
		translationSeed = `INSERT INTO alert_translations
			(id, alert_id, language, field, text, source_sha256, created_at, updated_at)
			VALUES (?1, 1, 'l' || ?1, 'header', ?2, '', 0, 0)`
		translationRead = "SELECT coalesce((SELECT text FROM alert_translations WHERE id = ?), '(deleted)')"
	)
	for _, m := range []struct {
		name    string
		version int64
		setup   string // run once before seeding
		seed    string // takes (id, value)
		read    string // takes id
		cases   []textCase
	}{
		{name: "region default agency", version: 15, seed: regionSeed, read: regionRead, cases: asciiCases},
		{name: "alert description", version: 16, setup: regionSetup, seed: alertSeed, read: alertRead, cases: asciiCases},
		{name: "region default agency unicode", version: 17, seed: regionSeed, read: regionRead, cases: unicodeCases},
		{name: "alert description unicode", version: 17, setup: regionSetup, seed: alertSeed, read: alertRead, cases: unicodeCases},
		{
			name: "alert translation", version: 17, setup: translationSetup,
			seed: translationSeed, read: translationRead, cases: translationCases,
		},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			db, p := openMigrationProvider(t)
			if _, err := p.UpTo(ctx, m.version-1); err != nil {
				t.Fatalf("UpTo(%d): %v", m.version-1, err)
			}
			if m.setup != "" {
				if _, err := db.ExecContext(ctx, m.setup); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			for i, c := range m.cases {
				if _, err := db.ExecContext(ctx, m.seed, i+1, c.stored); err != nil {
					t.Fatalf("seed row %d: %v", i+1, err)
				}
			}
			check := func(stage string) {
				t.Helper()
				for i, c := range m.cases {
					var got string
					if err := db.QueryRowContext(ctx, m.read, i+1).Scan(&got); err != nil {
						t.Fatalf("%s: read row %d: %v", stage, i+1, err)
					}
					if got != c.want {
						t.Errorf("%s: stored %q became %q, want %q", stage, c.stored, got, c.want)
					}
				}
			}

			if _, err := p.UpTo(ctx, m.version); err != nil {
				t.Fatalf("UpTo(%d): %v", m.version, err)
			}
			check("after up")
			if _, err := p.DownTo(ctx, m.version-1); err != nil {
				t.Fatalf("DownTo(%d): %v", m.version-1, err)
			}
			check("after down")
		})
	}
}

// allSpaces returns every rune unicode.IsSpace reports, in one string: the
// full set strings.TrimSpace strips.
func allSpaces() string {
	var b strings.Builder
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// TestFeed exercises Feed through the generated Go bindings rather than by
// hand-running SQL: an earlier review verified the FeedAlerts/FeedTranslations
// SQL by hand and missed that a bare `LIMIT ?` mixed with an
// explicitly-numbered sqlc.arg was numbered as a fourth, unfilled
// placeholder, so every real Feed call failed with "missing argument with
// index 4" even though the hand-run SQL was correct.
func TestFeed(t *testing.T) {
	t.Parallel()

	store := sqlitetest.Open(t)

	ctx := context.Background()
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{
		ID: 1, Name: "Puget Sound", OBABaseURL: "https://api.example.org/", Active: true,
	}}, now); err != nil {
		t.Fatalf("UpsertFromDirectory: %v", err)
	}

	repo := store.Alerts()

	first, createErr := repo.Create(ctx, alerts.NewAlert{
		RegionID: 1, AgencyID: "40", HeaderText: "First alert",
		Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
		StartTime: now,
	}, now)
	if createErr != nil {
		t.Fatalf("Create(first): %v", createErr)
	}
	if err := repo.SetPublished(ctx, first.ID, true, now); err != nil {
		t.Fatalf("SetPublished(first): %v", err)
	}
	if err := repo.UpsertTranslation(ctx, first.ID, alerts.Translation{
		Language: "es", Field: alerts.FieldHeader, Text: "Primera alerta",
		SourceSHA256: alerts.SourceHash("First alert"),
	}, now); err != nil {
		t.Fatalf("UpsertTranslation(first): %v", err)
	}

	later := now.Add(time.Hour)
	second, createErr := repo.Create(ctx, alerts.NewAlert{
		RegionID: 1, AgencyID: "40", HeaderText: "Second alert",
		Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
		StartTime: later,
	}, later)
	if createErr != nil {
		t.Fatalf("Create(second): %v", createErr)
	}
	if err := repo.SetPublished(ctx, second.ID, true, later); err != nil {
		t.Fatalf("SetPublished(second): %v", err)
	}
	if err := repo.UpsertTranslation(ctx, second.ID, alerts.Translation{
		Language: "es", Field: alerts.FieldHeader, Text: "Segunda alerta",
		SourceSHA256: alerts.SourceHash("Second alert"),
	}, later); err != nil {
		t.Fatalf("UpsertTranslation(second): %v", err)
	}

	feed, feedErr := repo.Feed(ctx, 1, false, 10)
	if feedErr != nil {
		t.Fatalf("Feed: %v", feedErr)
	}
	if len(feed) != 2 {
		t.Fatalf("len(feed) = %d, want 2", len(feed))
	}

	// Newest first: second alert (later StartTime) precedes first.
	if feed[0].ID != second.ID {
		t.Errorf("feed[0].ID = %d, want %d (second, newest first)", feed[0].ID, second.ID)
	}
	if feed[1].ID != first.ID {
		t.Errorf("feed[1].ID = %d, want %d (first)", feed[1].ID, first.ID)
	}

	if len(feed[0].Translations) != 1 || feed[0].Translations[0].Text != "Segunda alerta" {
		t.Errorf("feed[0].Translations = %+v, want [{...Text: Segunda alerta}]", feed[0].Translations)
	}
	if len(feed[1].Translations) != 1 || feed[1].Translations[0].Text != "Primera alerta" {
		t.Errorf("feed[1].Translations = %+v, want [{...Text: Primera alerta}]", feed[1].Translations)
	}
}

// TestUpdate_ConcurrentEditsDoNotLoseWrites reproduces the finding that
// alertRepo.Update performed GetAlert then UpdateAlert with no enclosing
// transaction: two concurrent `alert edit` invocations could both read the
// same pre-edit row, each merge only its own Patch field, and both write
// every column back, so the second silently discarded the first's edit --
// violating the Repository doc comment's promise that implementations are
// safe for concurrent use. Update now wraps the read-modify-write in one
// transaction; SQLite is single-writer, so what must never happen is both
// concurrent calls reporting success while the final row is missing one of
// the two edits -- a call reporting an error (lost the race to a lock or a
// stale snapshot) is an acceptable, non-silent outcome.
//
// The race this guards against is real but narrow (the unguarded version
// loses roughly 1-2 edits per 100 attempts in local measurement): a single
// pair of concurrent calls passes even against the old, unguarded code often
// enough to be useless as a regression test. Running many independent
// attempts and failing on the first lost update makes the test a reliable
// detector while staying well under a second.
func TestUpdate_ConcurrentEditsDoNotLoseWrites(t *testing.T) {
	t.Parallel()

	const attempts = 100

	for i := range attempts {
		store := sqlitetest.Open(t)
		ctx := context.Background()
		now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

		if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{
			ID: 1, Name: "Region 1", OBABaseURL: "https://example.org/", Active: true,
		}}, now); err != nil {
			t.Fatalf("attempt %d: UpsertFromDirectory: %v", i, err)
		}

		created, err := store.Alerts().Create(ctx, alerts.NewAlert{
			RegionID: 1, AgencyID: "40", HeaderText: "Original header",
			DescriptionText: "Original description",
			Cause:           "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
			StartTime: now,
		}, now)
		if err != nil {
			t.Fatalf("attempt %d: Create: %v", i, err)
		}

		newHeader := "Updated header"
		newDescription := "Updated description"

		var headerErr, descErr error
		var wg sync.WaitGroup
		start := make(chan struct{})

		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, headerErr = store.Alerts().Update(ctx, created.ID, alerts.Patch{HeaderText: &newHeader}, now.Add(time.Minute))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, descErr = store.Alerts().Update(ctx, created.ID, alerts.Patch{DescriptionText: &newDescription}, now.Add(time.Minute))
		}()
		close(start)
		wg.Wait()

		if headerErr != nil && descErr != nil {
			t.Fatalf("attempt %d: both concurrent Update calls failed: header=%v, description=%v", i, headerErr, descErr)
		}

		got, err := store.Alerts().Get(ctx, created.ID)
		if err != nil {
			t.Fatalf("attempt %d: Get: %v", i, err)
		}

		// A call reporting an error legitimately did not apply its edit --
		// an acceptable outcome. What must never happen is a call reporting
		// SUCCESS while its edit is nonetheless missing from the final row.
		if headerErr == nil && got.HeaderText != newHeader {
			t.Fatalf("attempt %d: Update(header) reported success but final HeaderText = %q, want %q -- lost update", i, got.HeaderText, newHeader)
		}
		if descErr == nil && got.DescriptionText != newDescription {
			t.Fatalf("attempt %d: Update(description) reported success but final DescriptionText = %q, want %q -- lost update", i, got.DescriptionText, newDescription)
		}
	}
}

// TestConformance runs the shared store conformance suite against the
// SQLite adapter. When a Postgres adapter is added, it runs the same suite
// unchanged to prove behavioral equivalence.
func TestConformance(t *testing.T) {
	t.Parallel()

	storetest.RunAlertRepository(t, func(t *testing.T) (alerts.Repository, regions.Repository) {
		t.Helper()
		store := sqlitetest.Open(t)
		return store.Alerts(), store.Regions()
	})
}

// TestAuthRepositoryConformance runs the shared auth conformance suite against
// the SQLite adapter. The users/sessions migration test above asserts only
// that the tables exist; this suite is what pins the behavior that depends on
// their column types, foreign key, and expiry semantics.
func TestAuthRepositoryConformance(t *testing.T) {
	t.Parallel()

	storetest.RunAuthRepository(t, func(t *testing.T) auth.Repository {
		t.Helper()
		return sqlitetest.Open(t).Auth()
	})
}

// TestPushRegistrationConformance runs the shared push registration
// conformance suite against the SQLite adapter. When a Postgres adapter is
// added, it runs the same suite unchanged to prove behavioral equivalence.
func TestPushRegistrationConformance(t *testing.T) {
	t.Parallel()

	storetest.RunPushRegistrationRepository(t, func(t *testing.T) (pushreg.Repository, regions.Repository) {
		s := sqlitetest.Open(t)
		return s.PushRegs(), s.Regions()
	})
}

// TestAlarmConformance runs the shared alarm conformance suite against the
// SQLite adapter. When a Postgres adapter is added, it runs the same suite
// unchanged to prove behavioral equivalence.
func TestAlarmConformance(t *testing.T) {
	t.Parallel()

	storetest.RunAlarmRepository(t, func(t *testing.T) (alarms.Repository, regions.Repository) {
		s := sqlitetest.Open(t)
		return s.Alarms(), s.Regions()
	})
}

// TestLeaseConformance runs the shared lease suite against the SQLite
// adapter; a Postgres adapter runs it unchanged.
func TestLeaseConformance(t *testing.T) {
	t.Parallel()
	storetest.RunLeaseRepository(t, func(t *testing.T) lease.Repository {
		return sqlitetest.Open(t).Leases()
	})
}

// TestLiveActivityRepositoryConformance runs the shared live activity suite
// against the SQLite adapter (design spec §8).
func TestLiveActivityRepositoryConformance(t *testing.T) {
	t.Parallel()
	storetest.RunLiveActivityRepository(t, func(t *testing.T) (liveactivities.Repository, regions.Repository) {
		t.Helper()
		store := sqlitetest.Open(t)
		return store.LiveActivities(), store.Regions()
	})
}

// TestSurveyConformance runs the shared survey conformance suite against
// the SQLite adapter through the production Open, so the _txlock=immediate
// DSN the concurrency subtest depends on is the one production uses.
func TestSurveyConformance(t *testing.T) {
	t.Parallel()

	storetest.RunSurveyRepository(t, func(t *testing.T) (surveys.Repository, regions.Repository) {
		s := sqlitetest.Open(t)
		return s.Surveys(), s.Regions()
	})
}

// TestAPIKeyRepositoryConformance runs the shared API key conformance suite
// against the SQLite adapter (design spec section 8).
func TestAPIKeyRepositoryConformance(t *testing.T) {
	t.Parallel()

	storetest.RunAPIKeyRepository(t, func(t *testing.T) (apikey.Repository, regions.Repository) {
		t.Helper()
		store := sqlitetest.Open(t)
		return store.APIKeys(), store.Regions()
	})
}

// TestAlertPushRepository runs the shared alert push conformance suite
// against the SQLite adapter (design spec sections 2.6-2.9).
func TestAlertPushRepository(t *testing.T) {
	t.Parallel()

	storetest.RunAlertPushRepository(t, func(t *testing.T) (alertpush.Repository, alerts.Repository, regions.Repository) {
		t.Helper()
		store := sqlitetest.Open(t)
		return store.AlertPushes(), store.Alerts(), store.Regions()
	})
}

// TestAlertPushFailuresStoreOnlyHashes pins design spec section 2.8: the
// failure table must never hold a plaintext device token. Only reading the
// stored column back through a raw connection can show this -- the
// conformance suite never sees the column, and RecordFailure would behave
// identically if it stored the token itself. This test file is package
// sqlite_test, so it opens its own *sql.DB on the path OpenAt returns, as
// TestMigrateCreatesAuthTables does.
func TestAlertPushFailuresStoreOnlyHashes(t *testing.T) {
	t.Parallel()

	const token = "PLAINTEXT-TOKEN"

	path, store := sqlitetest.OpenAt(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{
		ID: 1, Name: "Region 1", OBABaseURL: "https://example.org/", Active: true,
	}}, now); err != nil {
		t.Fatalf("UpsertFromDirectory: %v", err)
	}
	alert, alertErr := store.Alerts().Create(ctx, alerts.NewAlert{
		RegionID: 1, AgencyID: "40", HeaderText: "Route 44 detour",
		Cause: "CONSTRUCTION", Effect: "DETOUR", Severity: "WARNING", StartTime: now,
	}, now)
	if alertErr != nil {
		t.Fatalf("Create alert: %v", alertErr)
	}
	push, pushErr := store.AlertPushes().Create(ctx, alertpush.NewPush{
		AlertID: alert.ID, RegionID: 1, Audience: alertpush.AudienceAll,
		Messages: alertpush.Messages{"en": {Title: "Route 44 detour", Body: "Buses skip 3rd Ave."}},
	}, now)
	if pushErr != nil {
		t.Fatalf("Create push: %v", pushErr)
	}
	if err := store.AlertPushes().SetDeviceCount(ctx, push.ID, 1, now); err != nil {
		t.Fatalf("SetDeviceCount: %v", err)
	}
	if _, err := store.AlertPushes().RecordFailure(ctx, push.ID, token, "Unregistered", now); err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}

	db, openErr := sql.Open("sqlite", path)
	if openErr != nil {
		t.Fatalf("sql.Open: %v", openErr)
	}
	defer db.Close()

	var stored string
	if err := db.QueryRowContext(ctx, "SELECT token_sha256 FROM alert_push_failures").Scan(&stored); err != nil {
		t.Fatalf("SELECT token_sha256: %v", err)
	}
	if stored == token {
		t.Fatal("alert_push_failures.token_sha256 holds the plaintext token")
	}
	sum := sha256.Sum256([]byte(token))
	if want := hex.EncodeToString(sum[:]); stored != want {
		t.Errorf("token_sha256 = %q, want %q (hex sha256 of the token)", stored, want)
	}
}

// TestCreateRegionKeyRefusesAnUndefinedScopeBeforeWriting pins that an
// undefined scope is caught on the way in, not on the way back out.
// apikey.Scopes is a bare slice of a bare string type, so apikey.Scopes{
// "admin"} compiles at any call site; if CreateRegionKey validated only the
// RETURNING row it would have already committed a cell no reader can decode,
// and because the list mapper stops at the first bad row, one such key would
// take the whole region's `key list` down with it. Hence the raw COUNT(*):
// the write must not have happened at all.
func TestCreateRegionKeyRefusesAnUndefinedScopeBeforeWriting(t *testing.T) {
	t.Parallel()

	path, store := sqlitetest.OpenAt(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{
		ID: 1, Name: "Region 1", OBABaseURL: "https://example.org/", Active: true,
	}}, now); err != nil {
		t.Fatalf("UpsertFromDirectory: %v", err)
	}

	_, err := store.APIKeys().CreateRegionKey(ctx, 1, "bad", "h-bad",
		apikey.Scopes{"admin"}, apikey.Actor{Kind: apikey.ActorCLI}, now)
	if !errors.Is(err, apikey.ErrUnknownScope) {
		t.Fatalf("CreateRegionKey with an undefined scope: err = %v, want ErrUnknownScope", err)
	}

	db, openErr := sql.Open("sqlite", path)
	if openErr != nil {
		t.Fatalf("sql.Open: %v", openErr)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM region_api_keys").Scan(&n); err != nil {
		t.Fatalf("SELECT COUNT(*): %v", err)
	}
	if n != 0 {
		t.Errorf("region_api_keys holds %d rows after a refused create, want 0", n)
	}

	// The region's listing must still work: this is the blast radius a
	// committed bad row would have had.
	keys, listErr := store.APIKeys().ListRegionKeys(ctx, 1)
	if listErr != nil {
		t.Fatalf("ListRegionKeys after a refused create: %v", listErr)
	}
	if len(keys) != 0 {
		t.Errorf("ListRegionKeys = %+v, want none", keys)
	}
}

func TestRegionCentroidTriggersNameTheInvariant(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.Open(t)
	repo, ok := store.Regions().(storetest.HalfSetCentroidWriter)
	if !ok {
		t.Fatal("sqlite region repo does not implement HalfSetCentroidWriter")
	}
	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{
		{ID: 1, Name: "Whole", OBABaseURL: "https://a.example/", Active: true,
			Centroid: &regions.LatLon{Lat: 47.75, Lon: -122.49}},
	}, time.Unix(0, 0)); err != nil {
		t.Fatalf("UpsertFromDirectory: %v", err)
	}

	const wantMsg = "latitude and longitude must be set together"
	if err := repo.WriteHalfSetCentroidForTest(ctx, 1); err == nil || !strings.Contains(err.Error(), wantMsg) {
		t.Errorf("UPDATE error = %v, want it to mention %q", err, wantMsg)
	}
	if err := repo.InsertHalfSetCentroidForTest(ctx, 2); err == nil || !strings.Contains(err.Error(), wantMsg) {
		t.Errorf("INSERT error = %v, want it to mention %q", err, wantMsg)
	}
}

// TestMigrateAdminParityColumns pins migrations 23 and 24 against rows that
// predate them, as production holds for eight regions: an existing survey
// reads require_stop_id_in_response = false, and an existing translation
// reads status and translated_at as NULL ("unknown", never a guessed
// "edited" or "machine"). Down drops the columns again.
func TestMigrateAdminParityColumns(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db, p := openMigrationProvider(t)
	if _, err := p.UpTo(ctx, 22); err != nil {
		t.Fatalf("UpTo(22): %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO regions (id, region_name, oba_base_url, synced_at, created_at, updated_at)
		 VALUES (1, 'Puget Sound', 'https://a.example.org/', 0, 0, 0)`,
		`INSERT INTO alerts (id, region_id, agency_id, header_text, start_time, created_at, updated_at)
		 VALUES (1, 1, '1', 'Detour', 0, 0, 0)`,
		`INSERT INTO alert_translations (alert_id, language, field, text, source_sha256, created_at, updated_at)
		 VALUES (1, 'es', 'header', 'Desvio', 'x', 0, 0)`,
		`INSERT INTO studies (id, region_id, name, created_at, updated_at) VALUES (1, 1, 'Study', 0, 0)`,
		`INSERT INTO surveys (id, study_id, name, created_at, updated_at) VALUES (1, 1, 'Survey', 0, 0)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
	if _, err := p.UpTo(ctx, 24); err != nil {
		t.Fatalf("UpTo(24): %v", err)
	}
	var require bool
	if err := db.QueryRowContext(ctx, "SELECT require_stop_id_in_response FROM surveys WHERE id = 1").Scan(&require); err != nil {
		t.Fatalf("read survey: %v", err)
	}
	if require {
		t.Error("existing survey migrated to require_stop_id_in_response = true")
	}
	var status sql.NullString
	var translatedAt sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT status, translated_at FROM alert_translations WHERE alert_id = 1").
		Scan(&status, &translatedAt); err != nil {
		t.Fatalf("read translation: %v", err)
	}
	if status.Valid || translatedAt.Valid {
		t.Errorf("existing translation migrated to status=%v translated_at=%v, want both NULL", status, translatedAt)
	}
	if _, err := db.ExecContext(ctx, `UPDATE alert_translations SET status = 'robot' WHERE alert_id = 1`); err == nil {
		t.Error("status accepted a value outside machine/edited")
	}
	if _, err := p.DownTo(ctx, 22); err != nil {
		t.Fatalf("DownTo(22): %v", err)
	}
}

// TestDeliveryRepository runs the shared delivery conformance suite against
// the SQLite adapter (admin parity contract section C).
func TestDeliveryRepository(t *testing.T) {
	t.Parallel()

	storetest.RunDeliveryRepository(t, func(t *testing.T) storetest.DeliveryStores {
		t.Helper()
		store := sqlitetest.Open(t)
		return storetest.DeliveryStores{
			Deliveries: store.Deliveries(), Regions: store.Regions(),
			Alerts: store.Alerts(), AlertPushes: store.AlertPushes(),
		}
	})
}

// TestPushDeliveriesStoreNoToken pins that a delivery row holds no device
// token: only a suffix and, for alert rows, a hash. Only a raw read of every
// column can show it.
func TestPushDeliveriesStoreNoToken(t *testing.T) {
	t.Parallel()
	const token = "PLAINTEXT-DELIVERY-TOKEN-0123456789"
	path, store := sqlitetest.OpenAt(t)
	ctx := context.Background()
	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{ID: 1, Name: "R", OBABaseURL: "https://r.example/"}}, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	rec := deliveries.NewRecorder(store.Deliveries(), func() time.Time { return time.Unix(100, 0) }, nil)
	rec.Record(ctx, deliveries.Delivery{RegionID: 1, Kind: deliveries.KindAlert, Platform: deliveries.PlatformIOS,
		Status: deliveries.StatusSubmitted, TokenSuffix: deliveries.TokenSuffix(token), TokenHash: deliveries.TokenHash(token)})
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var dump string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(
		kind || platform || status || error_message || COALESCE(notif_id, '') || token_suffix || token_sha256, '|')
		FROM push_deliveries`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	if dump == "" || strings.Contains(dump, token) {
		t.Fatalf("push_deliveries row = %q; must not contain the token", dump)
	}
}

// TestGatewayRepository runs the shared gateway probe conformance suite
// against the SQLite adapter (admin parity contract item 15).
func TestGatewayRepository(t *testing.T) {
	t.Parallel()
	storetest.RunGatewayRepository(t, func(t *testing.T) gateway.Repository {
		t.Helper()
		return sqlitetest.Open(t).Gateway()
	})
}
