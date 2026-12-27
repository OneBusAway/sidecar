package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestAdminSurveyResponsesJSONL(t *testing.T) {
	t.Parallel()
	f := newAdminFixtureWith(t, true, func(d *Deps) { d.AdminListCap = 1 })
	surveyID := f.seedSurveyWithResponses(t, regionPuget, []string{"Bus\nthen walk", "電車"})
	_, err := f.store.Surveys().CreateResponse(t.Context(), surveys.NewResponse{
		SurveyID: surveyID, PublicID: "empty-response", UserIdentifier: "rider-device",
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}

	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/responses.jsonl", surveyID)
	rec := f.do(http.MethodGet, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200: %s", rec.Code, rec.Body.String())
	}
	headers := map[string]string{
		"Content-Type":           "application/x-ndjson",
		"Content-Disposition":    fmt.Sprintf(`attachment; filename="survey-%d-responses.jsonl"`, surveyID),
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	}
	for header, want := range headers {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q; want %q", header, got, want)
		}
	}
	lines := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines; want 3", len(lines))
	}
	for i, want := range []string{"Bus\nthen walk", "電車", ""} {
		var row surveys.ResponseDocument
		if err := json.Unmarshal([]byte(lines[i]), &row); err != nil {
			t.Fatalf("decode line %d: %v", i, err)
		}
		if row.SurveyID != surveyID || row.Answers == nil {
			t.Errorf("submission %d = %+v; want survey %d and an answers array", i, row, surveyID)
		}
		if want == "" {
			if len(row.Answers) != 0 || row.PublicID != "empty-response" {
				t.Errorf("last submission = %+v; want unanswered submission", row)
			}
		} else if len(row.Answers) != 1 || row.Answers[0].Answer != want {
			t.Errorf("submission %d answers = %v; want %q", i, row.Answers, want)
		}
	}
}
