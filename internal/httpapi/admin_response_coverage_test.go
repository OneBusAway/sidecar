package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestAdminSurveyResponseCoverage(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	survey := seedSurveyCoverage(t, f, regionPuget)
	seedSurveyCoverage(t, f, regionTampa)

	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/responses?view=coverage", survey.ID)
	rec := f.do(http.MethodGet, path, "")
	got := object(t, rec, http.StatusOK)
	assertKeys(t, "coverage", got, []string{"responses", "questions"})
	if got["responses"] != float64(3) {
		t.Errorf("responses = %v; want 3", got["responses"])
	}
	questions := objectsOf(t, got["questions"])
	for i, answered := range []float64{2, 1, 0} {
		if i >= len(questions) {
			t.Fatalf("question coverage = %v, want three questions", questions)
		}
		want := map[string]any{
			"question_id": float64(survey.Questions[i].ID),
			"answered":    answered,
			"unanswered":  3 - answered,
		}
		if !reflect.DeepEqual(questions[i], want) {
			t.Errorf("question %d = %v, want %v", i, questions[i], want)
		}
	}
	if len(questions) != len(survey.Questions) {
		t.Errorf("question coverage = %v, want three authored questions only", questions)
	}

	foreign := fmt.Sprintf("/api/admin/v1/regions/0/surveys/%d/responses?view=coverage", survey.ID)
	f.assertStatus(t, http.MethodGet, foreign, "", http.StatusNotFound, "foreign survey coverage")
}

func seedSurveyCoverage(t *testing.T, f *adminFixture, regionID int64) surveys.Survey {
	t.Helper()
	repo := f.store.Surveys()
	study, err := repo.CreateStudy(t.Context(), regionID, "Coverage", "", testNow)
	if err != nil {
		t.Fatal(err)
	}
	survey, err := repo.CreateSurvey(t.Context(), study.ID, surveys.Definition{
		Name: "Trip questionnaire",
		Questions: []surveys.QuestionDefinition{
			{Content: surveys.Content{Type: surveys.TypeText, LabelText: "First"}},
			{Content: surveys.Content{Type: surveys.TypeText, LabelText: "Second"}},
			{Content: surveys.Content{Type: surveys.TypeText, LabelText: "Third"}},
		},
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	second := survey.Questions[1].ID
	answerSets := [][]surveys.Answer{
		{
			{QuestionID: survey.Questions[0].ID, Answer: "Private rider answer"},
			{QuestionID: second, Answer: "\u3000乗り換えなし\u00a0"},
		},
		{
			{QuestionID: survey.Questions[0].ID, Answer: "Another answer"},
			{QuestionID: second, Answer: " \t\r\n\u00a0\u3000 "},
			{QuestionID: 9999, Answer: "Answer from an old question"},
		},
		{},
	}
	for i, answers := range answerSets {
		_, err := repo.CreateResponse(t.Context(), surveys.NewResponse{
			SurveyID: survey.ID, PublicID: fmt.Sprintf("coverage-%d-%d", survey.ID, i),
			UserIdentifier: "rider-device", Answers: answers,
		}, testNow)
		if err != nil {
			t.Fatal(err)
		}
	}
	return survey
}
