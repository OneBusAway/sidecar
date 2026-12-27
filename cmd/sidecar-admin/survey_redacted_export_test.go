package main

import (
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestSurveyExportsCanOmitRiderDetails(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	surveyID := createSurvey(t, dbPath, createStudy(t, dbPath), surveyDoc)
	latitude, longitude := 47.12345, -122.23456
	input := surveys.NewResponse{
		SurveyID: surveyID, PublicID: "response-token", UserIdentifier: "device-identifier",
		StopIdentifier: "1_570", StopLatitude: &latitude, StopLongitude: &longitude,
		Answers: []surveys.Answer{{QuestionID: 1, Answer: "Fine"}, {QuestionID: 2, Answer: "Good"}},
	}
	if _, err := store.Surveys().CreateResponse(t.Context(), input, time.Unix(1800000000, 0)); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"csv", "jsonl"} {
		output, _, err := cli(t, dbPath, "survey", "responses", itoa(surveyID), "--format", format, "--omit-rider-details")
		if err != nil {
			t.Fatalf("%s export: %v", format, err)
		}
		for _, field := range []string{input.PublicID, input.UserIdentifier, "47.12345", "-122.23456"} {
			if strings.Contains(output, field) {
				t.Errorf("%s export retained rider metadata", format)
			}
		}
		if !strings.Contains(output, "1_570") || !strings.Contains(output, "Fine") || !strings.Contains(output, "Good") {
			t.Errorf("%s export lost transit or answer data: %q", format, output)
		}
		switch format {
		case "csv":
			rows, err := csv.NewReader(strings.NewReader(output)).ReadAll()
			if err != nil || len(rows) != 3 || rows[1][0] != "1" || rows[2][0] != "1" {
				t.Errorf("CSV grouping = %v, err=%v", rows, err)
			}
		case "jsonl":
			var row surveys.ResponseDocument
			if err := json.Unmarshal([]byte(output), &row); err != nil || row.PublicID != "1" || len(row.Answers) != 2 {
				t.Errorf("JSON Lines grouping = %+v, err=%v", row, err)
			}
		}
	}
	output, _, err := cli(t, dbPath, "survey", "responses", itoa(surveyID))
	if err != nil || !strings.Contains(output, input.UserIdentifier) || !strings.Contains(output, input.PublicID) {
		t.Errorf("standard export lost originals: %q, err=%v", output, err)
	}
}
