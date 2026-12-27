package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestSurveyResponsesJSONLinesKeepsAnswersTogether(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	id := createSurvey(t, dbPath, createStudy(t, dbPath), surveyDoc)
	repo := store.Surveys()
	survey, err := repo.GetSurvey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
	const text = "=literal note\nwith a second line"
	first := surveys.NewResponse{
		SurveyID: id, PublicID: "first", UserIdentifier: "device-1",
		Answers: []surveys.Answer{
			{QuestionID: survey.Questions[0].ID, Answer: "Fine"},
			{QuestionID: survey.Questions[1].ID, Answer: text},
		},
	}
	second := surveys.NewResponse{SurveyID: id, PublicID: "second", UserIdentifier: "device-2"}
	for _, response := range []surveys.NewResponse{first, second} {
		if _, createErr := repo.CreateResponse(t.Context(), response, at); createErr != nil {
			t.Fatal(createErr)
		}
	}
	stdout, _, err := cli(t, dbPath, "survey", "responses", itoa(id), "--format", "jsonl")
	if err != nil {
		t.Fatalf("survey responses --format jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("export has %d lines, want one per response", len(lines))
	}
	type exportedResponse struct {
		PublicID string           `json:"public_id"`
		Answers  []surveys.Answer `json:"answers"`
	}
	var decoded []exportedResponse
	for _, line := range lines {
		var row exportedResponse
		if decodeErr := json.Unmarshal([]byte(line), &row); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		decoded = append(decoded, row)
	}
	answered, empty := decoded[0], decoded[1]
	if answered.PublicID != "first" || len(answered.Answers) != 2 || answered.Answers[1].Answer != text {
		t.Errorf("first response = %+v, want the original two answers in order", answered)
	}
	if empty.PublicID != "second" || empty.Answers == nil || len(empty.Answers) != 0 {
		t.Errorf("second response = %+v, want an empty answers array", empty)
	}
}
