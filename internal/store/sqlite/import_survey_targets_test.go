package sqlite_test

import (
	"context"
	"slices"
	"testing"

	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

func TestImportedSurveyTargetsMatchAdminDefinitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := sqlitetest.Open(t)
	seedImportRegion(t, store)
	doc := importDoc()
	definition := &doc.Studies[0].Surveys[0]
	definition.VisibleStopList = []string{"  1_100 ", "", "1_200"}
	definition.VisibleRouteList = []string{"  "}
	if _, err := store.Import(ctx, doc, importBase); err != nil {
		t.Fatal(err)
	}
	survey, err := store.Surveys().GetSurvey(ctx, definition.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(survey.VisibleStopList, []string{"1_100", "1_200"}) || len(survey.VisibleRouteList) != 0 {
		t.Fatalf("survey targets after migration: stops %q, routes %q", survey.VisibleStopList, survey.VisibleRouteList)
	}
}
