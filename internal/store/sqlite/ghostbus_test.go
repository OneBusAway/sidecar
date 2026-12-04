package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
	"github.com/OneBusAway/sidecar/internal/store/storetest"
)

// TestGhostBusRepositoryConformance runs the shared ghost bus conformance
// suite against the SQLite adapter. When a Postgres adapter is added, it
// runs the same suite unchanged to prove behavioral equivalence.
func TestGhostBusRepositoryConformance(t *testing.T) {
	t.Parallel()

	storetest.RunGhostBusRepository(t, func(t *testing.T) (ghostbus.Repository, regions.Repository) {
		t.Helper()
		s := sqlitetest.Open(t)
		return s.GhostBus(), s.Regions()
	})
}

// TestGhostBusCreateOnlyMapsUniqueViolations verifies that non-UNIQUE errors
// mentioning ghost_bus_reports.region_id or ghost_bus_reports.public_identifier
// (for example CHECK or NOT NULL constraint failures) are surfaced directly
// rather than misclassified as ErrDuplicate or ErrTokenCollision.
func TestGhostBusCreateOnlyMapsUniqueViolations(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		msg  string
		want error
	}{
		{"check constraint naming region_id", "CHECK constraint failed: ghost_bus_reports.region_id", ghostbus.ErrDuplicate},
		{"not-null constraint naming public_identifier", "NOT NULL constraint failed: ghost_bus_reports.public_identifier", ghostbus.ErrTokenCollision},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, store := sqlitetest.OpenAt(t)
			ctx := context.Background()
			if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{
				ID: 1, Name: "Puget Sound", OBABaseURL: "https://example.org/", Active: true,
			}}, now); err != nil {
				t.Fatalf("UpsertFromDirectory: %v", err)
			}

			db, openErr := sql.Open("sqlite", path)
			if openErr != nil {
				t.Fatalf("sql.Open: %v", openErr)
			}
			defer db.Close()

			stmt := fmt.Sprintf(
				`CREATE TRIGGER reject_ghostbus BEFORE INSERT ON ghost_bus_reports BEGIN SELECT RAISE(ABORT, '%s'); END`,
				tc.msg,
			)
			if _, execErr := db.ExecContext(ctx, stmt); execErr != nil {
				t.Fatalf("CREATE TRIGGER: %v", execErr)
			}

			_, err := store.GhostBus().Create(ctx, ghostbus.NewReport{
				RegionID: 1, PublicID: "tok_test_00000000001", UserIdentifier: "u1",
				TripIdentifier: "trip-1", ServiceDate: 1000, WaitDurationMinutes: 15,
			}, now)
			if err == nil {
				t.Fatal("Create: expected error, got nil")
			}
			if errors.Is(err, tc.want) {
				t.Fatalf("Create mapped non-UNIQUE error (%q) to %v", tc.msg, tc.want)
			}
		})
	}
}
