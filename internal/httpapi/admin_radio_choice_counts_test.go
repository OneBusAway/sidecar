package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestAdminSurveyRadioChoiceCounts(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	repo := f.store.Surveys()
	study, err := repo.CreateStudy(t.Context(), regionPuget, "Travel choices", "", testNow)
	if err != nil {
		t.Fatal(err)
	}
	survey, err := repo.CreateSurvey(t.Context(), study.ID, surveys.Definition{
		Name: "Travel details",
		Questions: []surveys.QuestionDefinition{
			{Content: surveys.Content{Type: surveys.TypeRadio, LabelText: "How did you arrive?", Options: []string{"Bus", "Rail", "Bus"}}},
			{Content: surveys.Content{Type: surveys.TypeText, LabelText: "Tell us more"}},
			{Content: surveys.Content{Type: surveys.TypeCheckbox, LabelText: "Other modes", Options: []string{"Bus"}}},
		},
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for i, choice := range []string{"Bus", "Bus", "Former option", ""} {
		_, err := repo.CreateResponse(t.Context(), surveys.NewResponse{
			SurveyID: survey.ID, PublicID: fmt.Sprintf("choice-fixture-%d", i),
			UserIdentifier: "device-fixture",
			Answers: []surveys.Answer{
				{QuestionID: survey.Questions[0].ID, QuestionType: "radio", Answer: choice},
				{QuestionID: survey.Questions[1].ID, QuestionType: "text", Answer: "Free text fixture"},
				{QuestionID: survey.Questions[2].ID, QuestionType: "checkbox", Answer: `["Bus"]`},
			},
		}, testNow)
		if err != nil {
			t.Fatal(err)
		}
	}
	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/radio_choice_counts", survey.ID)
	got := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	assertKeys(t, "radio choice counts", got, []string{"choices"})
	choices := objectsOf(t, got["choices"])
	want := []map[string]any{
		{"question_id": float64(survey.Questions[0].ID), "choice": "Bus", "responses": float64(2)},
		{"question_id": float64(survey.Questions[0].ID), "choice": "Rail", "responses": float64(0)},
	}
	if !reflect.DeepEqual(choices, want) {
		t.Errorf("choices = %v, want %v", choices, want)
	}
	foreign := fmt.Sprintf("/api/admin/v1/regions/0/surveys/%d/radio_choice_counts", survey.ID)
	f.assertStatus(t, http.MethodGet, foreign, "", http.StatusNotFound, "foreign survey radio choice counts")
}
