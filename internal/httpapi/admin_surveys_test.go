package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

// minimalQuestionsJSON is the smallest "questions": [...] fragment
// Definition.Validate accepts: a single label question, which needs no
// options and (per Validate's set_required_param rule) is never Required
// regardless of what the document says. See
// internal/surveys/definition_test.go's validDefinition for the fixture
// this is derived from.
const minimalQuestionsJSON = `"questions":[{"content":{"type":"label","label_text":"q"}}]`

// TestAdminStudies_CRUD pins the study family's happy paths and codes.
func TestAdminStudies_CRUD(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	created := object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies",
		`{"name":"Fall 2026","description":"rider experience"}`), http.StatusCreated)
	assertKeys(t, "study", created, []string{"id", "name", "description", "created_at", "updated_at"})
	id := jsonID(t, created)

	got := object(t, f.do(http.MethodGet, fmt.Sprintf("/api/admin/v1/regions/1/studies/%d", id), ""), http.StatusOK)
	if got["name"] != "Fall 2026" {
		t.Errorf("name = %v", got["name"])
	}

	patched := object(t, f.do(http.MethodPatch, fmt.Sprintf("/api/admin/v1/regions/1/studies/%d", id),
		`{"name":"Fall 2026 (revised)"}`), http.StatusOK)
	if patched["name"] != "Fall 2026 (revised)" || patched["description"] != "rider experience" {
		t.Errorf("PATCH must merge, not replace: %v", patched)
	}

	list := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/studies", ""), http.StatusOK)
	if len(list) != 1 {
		t.Errorf("got %d studies, want 1", len(list))
	}
	if empty := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/0/studies", ""), http.StatusOK); len(empty) != 0 {
		t.Errorf("region 0 shows %d of region 1's studies", len(empty))
	}
	// A blank name is a well-formed body that fails domain validation: 422,
	// not 400 (design spec section 5, "Status codes").
	if rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"  "}`); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("blank name: status = %d, want 422", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{`); rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: status = %d, want 400", rec.Code)
	}
}

// TestAdminStudies_ForeignStudyIs404 -- the loader, not a post-hoc compare.
func TestAdminStudies_ForeignStudyIs404(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	id := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"a"}`), http.StatusCreated))

	for _, tc := range []struct{ method, body string }{
		{http.MethodGet, ""},
		{http.MethodPatch, `{"name":"hijacked"}`},
	} {
		rec := f.do(tc.method, fmt.Sprintf("/api/admin/v1/regions/0/studies/%d", id), tc.body)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s across regions: status = %d, want 404; body = %s", tc.method, rec.Code, rec.Body.String())
		}
	}
	after := object(t, f.do(http.MethodGet, fmt.Sprintf("/api/admin/v1/regions/1/studies/%d", id), ""), http.StatusOK)
	if after["name"] != "a" {
		t.Errorf("a refused PATCH still wrote: name = %v", after["name"])
	}
}

// TestAdminSurveys_StrictDecoding. DisallowUnknownFields, exactly as the CLI
// does: a misspelled show_on_maps must not silently hide a survey.
func TestAdminSurveys_StrictDecoding(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))

	body := fmt.Sprintf(`{"study_id":%d,"name":"q","show_on_maps":true,%s}`, studyID, minimalQuestionsJSON)
	rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(bodyText(rec), "show_on_maps") {
		t.Errorf("body = %q, want it to name the unknown field", bodyText(rec))
	}
}

// TestAdminSurveys_BodyCap: 256 KB, mapped to 400 with the operator-facing
// message rather than encoding/json's Go-developer wording.
func TestAdminSurveys_BodyCap(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))
	huge := fmt.Sprintf(`{"study_id":%d,"name":"%s",%s}`, studyID, strings.Repeat("a", 300*1024), minimalQuestionsJSON)

	rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", huge)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got, want := bodyText(rec), `{"error":"request body too large"}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestAdminSurveys_ServerOwnedFieldsRejected. id, study, created_at and
// updated_at round-trip out of `survey show`, so a client that pipes show
// into create must be told, not silently obeyed (design spec section 5.2).
func TestAdminSurveys_ServerOwnedFieldsRejected(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))

	for _, extra := range []string{
		`"id":5`, `"study":{"id":1,"name":"x","description":""}`,
		`"created_at":"2026-01-01T00:00:00.000Z"`, `"updated_at":"2026-01-01T00:00:00.000Z"`,
	} {
		body := fmt.Sprintf(`{"study_id":%d,"name":"q",%s,%s}`, studyID, extra, minimalQuestionsJSON)
		if rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", body); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d, want 422; body = %s", extra, rec.Code, rec.Body.String())
		}
	}
}

// TestAdminSurveys_ForeignStudyIsNotFound. The study_id arrives in the BODY,
// so this is what CreateSurveyInRegion's join condition exists for -- a
// loader-then-compare here would be the thing a refactor drops.
func TestAdminSurveys_ForeignStudyIsNotFound(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/0/studies", `{"name":"tampa"}`), http.StatusCreated))

	body := fmt.Sprintf(`{"study_id":%d,"name":"q",%s}`, studyID, minimalQuestionsJSON)
	if rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", body); rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404; body = %s", rec.Code, rec.Body.String())
	}
}

// TestAdminSurveys_RoundTrip: GET returns the same document PUT accepts.
func TestAdminSurveys_RoundTrip(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))
	created := object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys",
		fmt.Sprintf(`{"study_id":%d,"name":"q",%s}`, studyID, minimalQuestionsJSON)), http.StatusCreated)
	id := jsonID(t, created)

	shown := object(t, f.do(http.MethodGet, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id), ""), http.StatusOK)
	// The GET document carries the server-owned keys; PUT must reject them,
	// so a caller edits the document rather than replaying it verbatim. This
	// asserts the shape, not a blind round trip.
	assertKeys(t, "survey", shown, []string{
		"id", "name", "available", "start_date", "end_date", "show_on_map", "show_on_stops",
		"always_visible", "allows_multiple_responses", "require_stop_id_in_response",
		"visible_stop_list", "visible_route_list", "questions", "study", "created_at", "updated_at",
	})
	if shown["require_stop_id_in_response"] != false {
		t.Errorf("require_stop_id_in_response default = %v, want false", shown["require_stop_id_in_response"])
	}

	updated := object(t, f.do(http.MethodPut, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id),
		fmt.Sprintf(`{"name":"q2",%s}`, minimalQuestionsJSON)), http.StatusOK)
	if updated["name"] != "q2" {
		t.Errorf("name = %v, want q2", updated["name"])
	}
	// PUT cannot move a survey between studies.
	if rec := f.do(http.MethodPut, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id),
		fmt.Sprintf(`{"study_id":%d,"name":"q3",%s}`, studyID, minimalQuestionsJSON)); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("study_id on PUT: status = %d, want 422", rec.Code)
	}
}

// TestAdminSurveys_RequireStopID: require_stop_id_in_response is accepted on
// POST and PUT, round-trips in the survey document and the list summary
// (next to the other display flags), and is validated exactly as
// OBACloud's SurveyData was: only on a show_on_stops, non-map survey.
func TestAdminSurveys_RequireStopID(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))
	created := object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys",
		fmt.Sprintf(`{"study_id":%d,"name":"q","show_on_stops":true,"require_stop_id_in_response":true,%s}`,
			studyID, minimalQuestionsJSON)), http.StatusCreated)
	if created["require_stop_id_in_response"] != true {
		t.Fatalf("POST body require_stop_id_in_response = %v, want true", created["require_stop_id_in_response"])
	}
	id := jsonID(t, created)
	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id)
	if got := object(t, f.do(http.MethodGet, path, ""), http.StatusOK); got["require_stop_id_in_response"] != true {
		t.Errorf("GET require_stop_id_in_response = %v, want true", got["require_stop_id_in_response"])
	}
	list := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/surveys", ""), http.StatusOK)
	if len(list) != 1 || list[0]["require_stop_id_in_response"] != true {
		t.Errorf("list = %v, want require_stop_id_in_response true", list)
	}

	// PUT without the key clears it (PUT is a replace, like every other flag).
	updated := object(t, f.do(http.MethodPut, path, fmt.Sprintf(`{"name":"q","show_on_stops":true,%s}`, minimalQuestionsJSON)), http.StatusOK)
	if updated["require_stop_id_in_response"] != false {
		t.Errorf("PUT without the key: require_stop_id_in_response = %v, want false", updated["require_stop_id_in_response"])
	}

	for name, body := range map[string]string{
		"without show_on_stops": `{"name":"q","require_stop_id_in_response":true}`,
		"with show_on_map":      `{"name":"q","show_on_stops":true,"show_on_map":true,"require_stop_id_in_response":true}`,
	} {
		rec := f.do(http.MethodPut, path, body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d, want 422; body = %s", name, rec.Code, rec.Body.String())
		}
	}
}

// seedAnsweredSurvey creates a study and a one-question survey in region 1
// through the API and files one response against it directly in the store
// (the rider endpoint is form-encoded and throttled, and has its own
// coverage in surveys_test.go; these tests need a response row, not a
// second exercise of that endpoint).
func (f *adminFixture) seedAnsweredSurvey(t *testing.T, publicID string) (studyID, surveyID int64) {
	t.Helper()
	studyID = jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))
	surveyID = jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys",
		fmt.Sprintf(`{"study_id":%d,"name":"q",%s}`, studyID, minimalQuestionsJSON)), http.StatusCreated))
	ctx := context.Background()
	s, err := f.store.Surveys().GetSurvey(ctx, surveyID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Surveys().CreateResponse(ctx, surveys.NewResponse{
		SurveyID: surveyID, PublicID: publicID, UserIdentifier: "dev-1",
		Answers: []surveys.Answer{{QuestionID: s.Questions[0].ID, QuestionType: "label", QuestionLabel: "q", Answer: "x"}},
	}, testNow); err != nil {
		t.Fatal(err)
	}
	return studyID, surveyID
}

// TestAdminSurveys_ResponsesDoNotBlockEdits: Postgres parity. Questions can
// be added, edited, reordered and removed after responses exist, and a
// survey with responses deletes (cascading them) with 204.
func TestAdminSurveys_ResponsesDoNotBlockEdits(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	_, id := f.seedAnsweredSurvey(t, "p1")
	ctx := context.Background()
	before, err := f.store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	// Keep the answered question (by id), add one ahead of it.
	changed := fmt.Sprintf(`{"name":"q2","questions":[{"content":{"type":"text","label_text":"new"}},`+
		`{"id":%d,"content":{"type":"label","label_text":"q (edited)"}}]}`, before.Questions[0].ID)
	got := object(t, f.do(http.MethodPut, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id), changed), http.StatusOK)
	questions, ok := got["questions"].([]any)
	if !ok || len(questions) != 2 {
		t.Fatalf("questions = %v", got["questions"])
	}
	keptID, _ := questions[1].(map[string]any)["id"].(float64)
	if int64(keptID) != before.Questions[0].ID {
		t.Errorf("kept question id = %v, want %d", keptID, before.Questions[0].ID)
	}
	resp, err := f.store.Surveys().GetResponse(ctx, "p1")
	if err != nil || len(resp.Answers) != 1 || resp.Answers[0].QuestionLabel != "q" {
		t.Errorf("stored response changed by a question edit: %+v, %v", resp, err)
	}

	// Removing every question is allowed too.
	if rec := f.do(http.MethodPut, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id), `{"name":"q3"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT removing every question: status = %d; body = %s", rec.Code, rec.Body.String())
	}

	// DELETE on a survey that has responses: 204, responses gone with it.
	rec := f.do(http.MethodDelete, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id), "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE with responses: status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}
	if _, err := f.store.Surveys().GetSurvey(ctx, id); !errors.Is(err, surveys.ErrNotFound) {
		t.Errorf("the survey still exists after a 204 delete: %v", err)
	}
	if _, err := f.store.Surveys().GetResponse(ctx, "p1"); !errors.Is(err, surveys.ErrNotFound) {
		t.Errorf("the survey's response outlived it: %v", err)
	}
}

// TestAdminStudies_Delete: DELETE /studies/{id} is 204 and cascades the
// study's surveys, questions and responses; another region's study is a
// 404 that deletes nothing; a second delete is a 404.
func TestAdminStudies_Delete(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID, surveyID := f.seedAnsweredSurvey(t, "p1")
	ctx := context.Background()
	path := fmt.Sprintf("/api/admin/v1/regions/1/studies/%d", studyID)

	if rec := f.do(http.MethodDelete, fmt.Sprintf("/api/admin/v1/regions/0/studies/%d", studyID), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-region DELETE: status = %d, want 404; body = %s", rec.Code, rec.Body.String())
	}
	if _, err := f.store.Surveys().GetStudy(ctx, studyID); err != nil {
		t.Fatalf("cross-region DELETE removed the study: %v", err)
	}

	rec := f.do(http.MethodDelete, path, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE: status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 carried a body: %q", rec.Body.String())
	}
	if _, err := f.store.Surveys().GetStudy(ctx, studyID); !errors.Is(err, surveys.ErrNotFound) {
		t.Errorf("study after delete: %v", err)
	}
	if _, err := f.store.Surveys().GetSurvey(ctx, surveyID); !errors.Is(err, surveys.ErrNotFound) {
		t.Errorf("survey after its study was deleted: %v", err)
	}
	if _, err := f.store.Surveys().GetResponse(ctx, "p1"); !errors.Is(err, surveys.ErrNotFound) {
		t.Errorf("response after its study was deleted: %v", err)
	}
	if got := errorText(t, f.do(http.MethodDelete, path, ""), http.StatusNotFound); got != "study not found" {
		t.Errorf("second DELETE body = %q", got)
	}
}

// TestAdminSurveys_ListCarriesResponseCounts: two surveys, one with two
// responses. Asserts study_id and response_count on each list entry, and
// that region 0's list is empty.
func TestAdminSurveys_ListCarriesResponseCounts(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))

	noResponses := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys",
		fmt.Sprintf(`{"study_id":%d,"name":"a",%s}`, studyID, minimalQuestionsJSON)), http.StatusCreated))
	twoResponses := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys",
		fmt.Sprintf(`{"study_id":%d,"name":"b",%s}`, studyID, minimalQuestionsJSON)), http.StatusCreated))

	ctx := context.Background()
	s, err := f.store.Surveys().GetSurvey(ctx, twoResponses)
	if err != nil {
		t.Fatal(err)
	}
	for i, publicID := range []string{"r1", "r2"} {
		if _, err := f.store.Surveys().CreateResponse(ctx, surveys.NewResponse{
			SurveyID: twoResponses, PublicID: publicID, UserIdentifier: fmt.Sprintf("dev-%d", i),
			Answers: []surveys.Answer{{QuestionID: s.Questions[0].ID, Answer: "x"}},
		}, testNow); err != nil {
			t.Fatal(err)
		}
	}

	list := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/surveys", ""), http.StatusOK)
	if len(list) != 2 {
		t.Fatalf("got %d surveys, want 2", len(list))
	}
	byID := make(map[int64]map[string]any, len(list))
	for _, entry := range list {
		byID[jsonID(t, entry)] = entry
	}

	if got := byID[noResponses]; got == nil || num(t, got, "response_count") != 0 || int64(num(t, got, "study_id")) != studyID {
		t.Errorf("no-response survey = %v", got)
	}
	if got := byID[twoResponses]; got == nil || num(t, got, "response_count") != 2 || int64(num(t, got, "study_id")) != studyID {
		t.Errorf("two-response survey = %v", got)
	}

	if empty := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/0/surveys", ""), http.StatusOK); len(empty) != 0 {
		t.Errorf("region 0 shows %d of region 1's surveys", len(empty))
	}
}

// TestAdminSurveys_PutPreservesQuestionIDs is the Rails-side round trip
// (migration design spec section 4.3): GET, strip the server-owned survey
// keys, edit, PUT -- with question ids left in place. The edited question
// keeps its id, the new one gets a fresh id, and a foreign id is 422.
func TestAdminSurveys_PutPreservesQuestionIDs(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))
	create := fmt.Sprintf(`{"study_id":%d,"name":"q","questions":[{"content":{"type":"text","label_text":"one"}},{"content":{"type":"text","label_text":"two"}}]}`, studyID)
	id := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", create), http.StatusCreated))
	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id)

	shown := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	questions, _ := shown["questions"].([]any)
	first, _ := questions[0].(map[string]any)
	second, _ := questions[1].(map[string]any)
	firstID, secondID := int64(num(t, first, "id")), int64(num(t, second, "id"))

	put := fmt.Sprintf(`{"name":"q","questions":[{"id":%d,"content":{"type":"text","label_text":"one, edited"}},{"content":{"type":"text","label_text":"three"}}]}`, firstID)
	updated := object(t, f.do(http.MethodPut, path, put), http.StatusOK)
	got, _ := updated["questions"].([]any)
	if len(got) != 2 {
		t.Fatalf("questions = %v, want 2", updated["questions"])
	}
	kept, _ := got[0].(map[string]any)
	added, _ := got[1].(map[string]any)
	if int64(num(t, kept, "id")) != firstID {
		t.Errorf("edited question id = %v, want %d", kept["id"], firstID)
	}
	if aid := int64(num(t, added, "id")); aid == firstID || aid == secondID {
		t.Errorf("added question id = %d, want a fresh id", aid)
	}

	foreign := fmt.Sprintf(`{"name":"q","questions":[{"id":%d,"content":{"type":"text","label_text":"x"}}]}`, secondID+1000)
	rec := f.do(http.MethodPut, path, foreign)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("foreign question id: status = %d, want 422; body = %s", rec.Code, rec.Body.String())
	}
	if got, want := bodyText(rec), fmt.Sprintf(`{"error":%q}`, surveys.ErrUnknownQuestion.Error()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	// Create refuses ids too: they are server-owned.
	withID := fmt.Sprintf(`{"study_id":%d,"name":"q","questions":[{"id":%d,"content":{"type":"text","label_text":"x"}}]}`, studyID, firstID)
	if rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", withID); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("question id on create: status = %d, want 422", rec.Code)
	}
}

// TestAdminSurveys_ButtonLabel: an external_survey question's button_label
// is one of the closed authoring set; it round-trips through the admin API
// and an unknown key is a 422 naming the field, not a silently stored value
// the apps would render as the default.
func TestAdminSurveys_ButtonLabel(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))
	doc := func(label string) string {
		return fmt.Sprintf(`{"study_id":%d,"name":"q","questions":[{"content":{"type":"external_survey","label_text":"Go","url":"https://e.org/s","button_label":%q}}]}`, studyID, label)
	}

	created := object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", doc("learn_more")), http.StatusCreated)
	shown := object(t, f.do(http.MethodGet, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", jsonID(t, created)), ""), http.StatusOK)
	content := shown["questions"].([]any)[0].(map[string]any)["content"].(map[string]any)
	if content["button_label"] != "learn_more" {
		t.Errorf("button_label = %v, want learn_more", content["button_label"])
	}

	rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", doc("Click Me"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown button_label: status = %d, want 422; body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(bodyText(rec), "button_label") {
		t.Errorf("body = %q, want it to name button_label", bodyText(rec))
	}
}

// TestAdminSurveys_CascadingDeletesAreAudited: a delete that takes rider
// responses with it leaves an audit line naming the region, the row, what
// went with it and who asked -- the only record once the rows are gone.
func TestAdminSurveys_CascadingDeletesAreAudited(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	f := newAdminFixtureWith(t, true, func(d *Deps) { d.Logger = slog.New(slog.NewJSONHandler(&logs, nil)) })

	_, surveyID := f.seedAnsweredSurvey(t, "p1")
	if rec := f.do(http.MethodDelete, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", surveyID), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("survey delete: status = %d", rec.Code)
	}
	studyID, _ := f.seedAnsweredSurvey(t, "p2")
	if rec := f.do(http.MethodDelete, fmt.Sprintf("/api/admin/v1/regions/1/studies/%d", studyID), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("study delete: status = %d", rec.Code)
	}

	var audits []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["audit"] == true {
			audits = append(audits, entry)
		}
	}
	if len(audits) != 2 {
		t.Fatalf("audit lines = %v, want two; logs:\n%s", audits, logs.String())
	}
	survey, study := audits[0], audits[1]
	if survey["msg"] != "admin: survey deleted" || survey["region_id"] != float64(1) || survey["survey_id"] != float64(surveyID) ||
		survey["responses_deleted"] != float64(1) {
		t.Errorf("survey audit = %v", survey)
	}
	if study["msg"] != "admin: study deleted" || study["study_id"] != float64(studyID) ||
		study["surveys_deleted"] != float64(1) || study["responses_deleted"] != float64(1) {
		t.Errorf("study audit = %v", study)
	}
	for _, a := range audits {
		caller, _ := a["caller"].(map[string]any)
		if caller["kind"] != "operator" || caller["username"] != "admin" {
			t.Errorf("audit caller = %v, want the operator", a["caller"])
		}
	}
}

func TestAdminStudies_PatchConcurrentDisjointPreservesAllFields(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies",
		`{"name":"initial","description":"initial desc"}`), http.StatusCreated))
	target := fmt.Sprintf("/api/admin/v1/regions/1/studies/%d", studyID)
	ctx := context.Background()

	const rounds = 25
	for round := range rounds {
		wantName := fmt.Sprintf("Name-%d", round)
		wantDesc := fmt.Sprintf("Desc-%d", round)
		patchConcurrently(t, f, target,
			fmt.Sprintf(`{"name":%q}`, wantName),
			fmt.Sprintf(`{"description":%q}`, wantDesc),
		)
		got, err := f.store.Surveys().GetStudy(ctx, studyID)
		if err != nil {
			t.Fatalf("round %d: GetStudy: %v", round, err)
		}
		if got.Name != wantName || got.Description != wantDesc {
			t.Fatalf("round %d: lost update: got=(name=%q desc=%q), want=(%q %q)",
				round, got.Name, got.Description, wantName, wantDesc)
		}
	}
}

func TestAdminSurveys_WindowSubsecondPrecision(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	studyID := jsonID(t, object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/studies", `{"name":"s"}`), http.StatusCreated))

	subsecondBody := fmt.Sprintf(
		`{"study_id":%d,"name":"subsecond","start_date":"2026-08-15T08:00:00.100Z","end_date":"2026-08-15T08:00:00.900Z",%s}`,
		studyID, minimalQuestionsJSON,
	)
	if rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", subsecondBody); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "end_date must be after start_date at whole-second precision") {
		t.Fatalf("POST same-second subsecond window: status = %d, want 422 with whole-second precision message; body = %s", rec.Code, rec.Body.String())
	}

	crossingBody := fmt.Sprintf(
		`{"study_id":%d,"name":"crossing","start_date":"2026-08-15T08:00:00.900Z","end_date":"2026-08-15T08:00:01.100Z",%s}`,
		studyID, minimalQuestionsJSON,
	)
	created := object(t, f.do(http.MethodPost, "/api/admin/v1/regions/1/surveys", crossingBody), http.StatusCreated)
	id := jsonID(t, created)
	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d", id)

	subsecondPutBody := fmt.Sprintf(
		`{"name":"subsecond","start_date":"2026-08-15T08:00:00.100Z","end_date":"2026-08-15T08:00:00.900Z",%s}`,
		minimalQuestionsJSON,
	)
	crossingPutBody := fmt.Sprintf(
		`{"name":"crossing","start_date":"2026-08-15T08:00:00.900Z","end_date":"2026-08-15T08:00:01.100Z",%s}`,
		minimalQuestionsJSON,
	)
	if rec := f.do(http.MethodPut, path, subsecondPutBody); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "end_date must be after start_date at whole-second precision") {
		t.Fatalf("PUT same-second subsecond window: status = %d, want 422 with whole-second precision message; body = %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodPut, path, crossingPutBody); rec.Code != http.StatusOK {
		t.Fatalf("PUT crossing whole-second boundary: status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
}

func TestAdminSurveys_StoreErrInvalidMaps422(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		err      error
		wantBody string
	}{
		{
			name:     "wrapped ValidationError preserves reason",
			err:      fmt.Errorf("sqlite: create survey: %w", surveys.Invalid(errors.New("end_date must be after start_date"))),
			wantBody: `{"error":"end_date must be after start_date"}`,
		},
		{
			name:     "bare ErrInvalid falls back to sentinel text",
			err:      fmt.Errorf("sqlite: create survey: %w", surveys.ErrInvalid),
			wantBody: `{"error":"invalid survey"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			writeSurveyStoreError(context.Background(), rec, slog.New(slog.DiscardHandler), "create survey", tc.err)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body = %s", rec.Code, rec.Body.String())
			}
			if got := bodyText(rec); got != tc.wantBody {
				t.Errorf("body = %q, want %q", got, tc.wantBody)
			}
		})
	}
}
