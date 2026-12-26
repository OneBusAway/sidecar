package httpapi

import (
	"context"
	"database/sql"
	"net/http"
	"testing"

	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

func TestFailedTranslationSaveKeepsBothOriginalFields(t *testing.T) {
	t.Parallel()
	path, store := sqlitetest.OpenAt(t)
	ctx := context.Background()
	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{{ID: regionPuget, Name: "Puget Sound", OBABaseURL: "https://example.org", Active: true}}, testNow); err != nil {
		t.Fatal(err)
	}
	f := newAdminFixtureWithDeps(t, func(d *Deps) { d.Alerts = store.Alerts() })
	id := f.createAlertIn(t, regionPuget, `{"header":"Detour","description":"Use another stop","start_time":"2026-08-15T14:00:00-07:00"}`)
	target := alertPath(regionPuget, id, "/translations/es")
	if got := f.do(http.MethodPut, target, `{"header":"Original","description":"Inicial"}`); got.Code != http.StatusOK {
		t.Fatalf("initial save: %s", got.Body)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.ExecContext(ctx, `CREATE TRIGGER fail_description BEFORE UPDATE OF text ON alert_translations WHEN NEW.field='description' BEGIN SELECT RAISE(ABORT,'simulated write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if got := f.do(http.MethodPut, target, `{"header":"Nuevo","description":"Nueva"}`); got.Code != http.StatusInternalServerError {
		t.Fatalf("failure response: %d %s", got.Code, got.Body)
	}
	got, err := store.Alerts().Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range got.Translations {
		if field.Text != "Original" && field.Text != "Inicial" {
			t.Errorf("partially published update: %+v", field)
		}
	}
}
