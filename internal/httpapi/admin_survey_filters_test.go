package httpapi

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestAdminSurveyCatalogFiltersByStudyAndRiderAvailability(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	const path = "/api/admin/v1/regions/1/surveys"
	createStudy := func(path, name string) int64 {
		t.Helper()
		return jsonID(t, object(t, f.do(http.MethodPost, path, fmt.Sprintf(`{"name":%q}`, name)), http.StatusCreated))
	}
	studyID := createStudy("/api/admin/v1/regions/1/studies", "Rider interviews")
	otherStudyID := createStudy("/api/admin/v1/regions/1/studies", "Accessibility")
	foreignStudyID := createStudy("/api/admin/v1/regions/0/studies", "Other region")

	createSurvey := func(path string, id int64, name, options string) {
		t.Helper()
		body := fmt.Sprintf(`{"study_id":%d,"name":%q,%s,%s}`, id, name, options, minimalQuestionsJSON)
		object(t, f.do(http.MethodPost, path, body), http.StatusCreated)
	}
	now := testNow.Truncate(time.Second)
	window := func(available bool, start, end time.Time) string {
		return fmt.Sprintf(`"available":%t,"start_date":%q,"end_date":%q`, available, start.Format(time.RFC3339), end.Format(time.RFC3339))
	}
	createSurvey(path, studyID, "ends now", window(true, now.Add(-time.Hour), now))
	createSurvey(path, studyID, "starts now", window(true, now, now.Add(time.Hour)))
	createSurvey(path, studyID, "starts later", window(true, now.Add(time.Second), now.Add(time.Hour)))
	createSurvey(path, studyID, "already ended", window(true, now.Add(-time.Hour), now.Add(-time.Second)))
	createSurvey(path, studyID, "unavailable", window(false, now, now.Add(time.Hour)))
	createSurvey(path, otherStudyID, "other study", `"available":true`)
	createSurvey("/api/admin/v1/regions/0/surveys", foreignStudyID, "other region", `"available":true`)

	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
		{"ordinary catalog", "", []string{"ends now", "starts now", "starts later", "already ended", "unavailable", "other study"}},
		{"active only", "?state=active", []string{"ends now", "starts now", "other study"}},
		{"study and active", fmt.Sprintf("?study_id=%d&state=active", studyID), []string{"ends now", "starts now"}},
		{"study only", fmt.Sprintf("?study_id=%d", otherStudyID), []string{"other study"}},
		{"scheduled", "?state=scheduled", []string{"starts later"}},
		{"ended", "?state=ended", []string{"already ended"}},
		{"unavailable", "?state=unavailable", []string{"unavailable"}},
		{"foreign study", fmt.Sprintf("?study_id=%d", foreignStudyID), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var names []string
			for _, row := range array(t, f.do(http.MethodGet, path+tc.query, ""), http.StatusOK) {
				names = append(names, row["name"].(string))
			}
			if !slices.Equal(names, tc.want) {
				t.Errorf("survey names = %v, want %v", names, tc.want)
			}
		})
	}
	for _, query := range []string{"?study_id=0", "?study_id=", "?study_id=abc", "?study_id=1&study_id=2", "?state=unknown", "?state=active&state=ended"} {
		if rec := f.do(http.MethodGet, path+query, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", query, rec.Code)
		}
	}
}
