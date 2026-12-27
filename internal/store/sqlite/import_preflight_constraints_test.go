package sqlite_test

import (
	"context"
	"testing"

	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

func TestImportDryRunExercisesDatabaseConstraints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := sqlitetest.Open(t)
	seedImportRegion(t, store)
	doc := importDoc()
	doc.Studies[0].Surveys[0].Questions[1].Position = doc.Studies[0].Surveys[0].Questions[0].Position
	if err := store.ValidateImport(ctx, doc, importBase); err == nil {
		t.Error("dry run accepted two questions at the same position")
	}
	if _, err := store.Import(ctx, doc, importBase); err == nil {
		t.Fatal("real import accepted duplicate question positions")
	}
	good := importDoc()
	if err := store.ValidateImport(ctx, good, importBase); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Alerts().Feed(ctx, good.RegionID, "", true, 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("preflight left committed alerts: %v, %v", rows, err)
	}
	if _, err := store.Import(ctx, good, importBase); err != nil {
		t.Fatal(err)
	}
}
