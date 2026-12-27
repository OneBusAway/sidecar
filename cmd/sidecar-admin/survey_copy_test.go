package main

import (
	"slices"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestSurveyCopyCreatesAnUnscheduledDraftWithNewQuestions(t *testing.T) {
	t.Parallel()
	path, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	studyID := createStudy(t, path)
	sourceID := createSurvey(t, path, studyID, surveyDoc)
	repo := store.Surveys()
	source, err := repo.GetSurvey(t.Context(), sourceID)
	if err != nil {
		t.Fatal(err)
	}
	if _, createErr := repo.CreateResponse(t.Context(), surveys.NewResponse{
		SurveyID:       sourceID,
		PublicID:       "previous-submission",
		UserIdentifier: "device-fixture",
		Answers:        []surveys.Answer{{QuestionID: source.Questions[0].ID, Answer: "Great"}},
	}, time.Unix(1800000000, 0)); createErr != nil {
		t.Fatal(createErr)
	}

	stdout, _, err := cli(t, path, "survey", "copy", itoa(sourceID), "--name", "October rider survey")
	if err != nil {
		t.Fatalf("survey copy: %v", err)
	}
	var id int64
	if _, parseErr := parseLine(stdout, "created survey %d", &id); parseErr != nil {
		t.Fatalf("parse %q: %v", stdout, parseErr)
	}
	draft, err := repo.GetSurvey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if draft.ID == sourceID || draft.StudyID != studyID || draft.Name != "October rider survey" ||
		draft.Available || draft.StartTime != nil || draft.EndTime != nil {
		t.Errorf("copy = %+v, want a new unscheduled draft in the same study", draft)
	}
	if draft.ShowOnStops != source.ShowOnStops || !slices.Equal(draft.VisibleStopList, source.VisibleStopList) {
		t.Errorf("copy lost stop targeting: %+v", draft)
	}
	if len(draft.Questions) != len(source.Questions) {
		t.Fatalf("copy questions = %d, want %d", len(draft.Questions), len(source.Questions))
	}
	for i, got := range draft.Questions {
		want := source.Questions[i]
		if got.ID == want.ID || got.Position != want.Position || got.Required != want.Required || !surveys.ContentEqual(got.Content, want.Content) {
			t.Errorf("copy question %d = %+v, want a new ID with the original content and position", i, got)
		}
	}
	for _, check := range []struct{ surveyID, count int64 }{{sourceID, 1}, {id, 0}} {
		if count, err := repo.CountResponses(t.Context(), check.surveyID); err != nil || count != check.count {
			t.Errorf("survey %d response count = %d, err=%v, want %d", check.surveyID, count, err, check.count)
		}
	}
}
