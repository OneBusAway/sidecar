package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestSurveyResponsesCreationWindow(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	study := createStudy(t, dbPath)
	survey := createSurvey(t, dbPath, study, surveyDoc)
	other := createSurvey(t, dbPath, study, surveyDoc)
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	for _, sample := range []struct {
		survey int64
		id     string
		offset time.Duration
	}{
		{survey, "early", -time.Second},
		{survey, "first", 0},
		{survey, "last", time.Second},
		{survey, "late", 2 * time.Second},
		{other, "foreign", 0},
	} {
		in := surveys.NewResponse{SurveyID: sample.survey, PublicID: sample.id, UserIdentifier: sample.id}
		if _, err := store.Surveys().CreateResponse(t.Context(), in, at.Add(sample.offset)); err != nil {
			t.Fatal(err)
		}
	}

	stdout, _, err := cli(t, dbPath, "survey", "responses", itoa(survey), "--format", "jsonl",
		"--since", at.Format(time.RFC3339), "--before", at.Add(2*time.Second).Format(time.RFC3339))
	if err != nil {
		t.Fatalf("export survey window: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("window exported %d responses, want 2", len(lines))
	}
	for i, want := range []string{"first", "last"} {
		var doc surveys.ResponseDocument
		if decodeErr := json.Unmarshal([]byte(lines[i]), &doc); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if doc.PublicID != want {
			t.Errorf("response %d = %q, want %q", i, doc.PublicID, want)
		}
	}
}
