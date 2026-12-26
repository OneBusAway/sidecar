package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestSurveyDeleteKeepsConcurrentlySubmittedResponse(t *testing.T) {
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	id := createSurvey(t, dbPath, createStudy(t, dbPath), `{"name":"Current rider survey"}`)
	ctx := t.Context()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	writer, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `INSERT INTO survey_responses
		(survey_id, public_id, user_identifier, created_at, updated_at)
		VALUES (?, 'concurrent-response', 'rider-a', 1797427800, 1797427800)`, id); err != nil {
		t.Fatal(err)
	}

	deleted := make(chan error, 1)
	go func() { deleted <- surveyDelete(ctx, store, []string{itoa(id)}) }()
	select {
	case err := <-deleted:
		t.Fatalf("delete returned during a rider response transaction: %v", err)
	case <-time.After(100 * time.Millisecond):
		// An unguarded COUNT can read the old WAL snapshot while the
		// subsequent DELETE waits for this writer to commit.
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err == nil || !strings.Contains(err.Error(), "1 response") || !strings.Contains(err.Error(), "--force") {
		t.Errorf("unforced delete = %v, want a refusal naming the response and --force", err)
	}
	if _, err := store.Surveys().GetResponse(ctx, "concurrent-response"); err != nil {
		t.Errorf("response committed before deletion was lost: %v", err)
	}
}

const surveyDoc = `{
  "name": "Rider satisfaction",
  "start_date": "2026-09-01T00:00:00-07:00",
  "end_date": "2026-09-30T23:59:00-07:00",
  "show_on_stops": true,
  "visible_stop_list": ["1_570", " 1_578 "],
  "questions": [
    {"required": true, "content": {"type": "radio", "label_text": "How was your trip?", "options": ["Great", "Bad"]}},
    {"content": {"type": "label", "label_text": "Thanks"}}
  ]
}`

func writeDoc(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "survey.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func createStudy(t *testing.T, dbPath string) int64 {
	t.Helper()
	stdout, _, err := cli(t, dbPath, "study", "create", "--region", "1", "--name", "World Cup", "--description", "From ST")
	if err != nil {
		t.Fatalf("study create: %v", err)
	}
	var id int64
	if _, err := parseLine(stdout, "created study %d", &id); err != nil {
		t.Fatalf("parse %q: %v", stdout, err)
	}
	return id
}

func createSurvey(t *testing.T, dbPath string, studyID int64, doc string) int64 {
	t.Helper()
	stdout, _, err := cli(t, dbPath, "survey", "create", "--study", itoa(studyID), "--file", writeDoc(t, doc))
	if err != nil {
		t.Fatalf("survey create: %v", err)
	}
	var id int64
	if _, err := parseLine(stdout, "created survey %d", &id); err != nil {
		t.Fatalf("parse %q: %v", stdout, err)
	}
	return id
}

func TestStudyCreateAndList(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	id := createStudy(t, dbPath)
	stdout, _, err := cli(t, dbPath, "study", "list", "--region", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, itoa(id)) || !strings.Contains(stdout, "World Cup") {
		t.Errorf("study list = %q", stdout)
	}
	if _, _, err := cli(t, dbPath, "study", "create", "--region", "1", "--name", " "); err == nil || !strings.Contains(err.Error(), "name") {
		t.Errorf("blank name: err = %v", err)
	}
	if _, _, err := cli(t, dbPath, "study", "create", "--region", "9", "--name", "x"); err == nil {
		t.Error("unknown region accepted")
	}
}

func TestSurveyCreateAppearsInRiderList(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	st := createStudy(t, dbPath)
	id := createSurvey(t, dbPath, st, surveyDoc)

	got, err := store.Surveys().GetSurvey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Rider satisfaction" || !got.Available || !got.ShowOnStops || got.ShowOnMap {
		t.Errorf("survey = %+v", got)
	}
	if got.StartTime == nil || got.StartTime.UTC().Format("2006-01-02T15:04:05Z") != "2026-09-01T07:00:00Z" {
		t.Errorf("StartTime = %v, want 07:00Z (explicit -07:00 offset honored)", got.StartTime)
	}
	if len(got.VisibleStopList) != 2 || got.VisibleStopList[1] != "1_578" {
		t.Errorf("VisibleStopList = %v, want trimmed", got.VisibleStopList)
	}
	if len(got.Questions) != 2 || got.Questions[1].Required {
		t.Errorf("questions = %+v", got.Questions)
	}
	stdout, _, err := cli(t, dbPath, "survey", "list", "--region", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "responses=0") || !strings.Contains(stdout, "available=true") {
		t.Errorf("survey list = %q", stdout)
	}
}

// TestSurveyCreateRejectsBadDocuments covers the two rejections that are the
// CLI's own -- readDocument's strict JSON decode -- rather than
// surveys.DefinitionFromDocument's validation, which moved to
// internal/surveys/codec_test.go now that POST/PUT /surveys shares it.
func TestSurveyCreateRejectsBadDocuments(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	st := createStudy(t, dbPath)
	tests := []struct{ name, doc, wantErr string }{
		{"unknown key", `{"name":"x","require_stop_id":true}`, "unknown field"},
		{"not json", `{`, "parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := cli(t, dbPath, "survey", "create", "--study", itoa(st), "--file", writeDoc(t, tt.doc))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
	list, err := store.Surveys().ListSurveys(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("rejected documents persisted %d surveys", len(list))
	}
}

// TestSurveyReadDocument_TrailingAndSizeCap pins that CLI survey authoring
// rejects concatenated JSON values, trailing non-whitespace tokens, and inputs
// larger than maxSurveyDocBytes on both files and stdin (matching POST/PUT
// /surveys and import), while allowing valid documents up to the cap and
// trailing whitespace before EOF.
func TestSurveyReadDocument_TrailingAndSizeCap(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	st := createStudy(t, dbPath)

	seedID := createSurvey(t, dbPath, st, `{"name":"Original"}`)

	const wrapper = `{"name":""}`
	overCap := `{"name":"` + strings.Repeat("a", maxSurveyDocBytes-len(wrapper)+1) + `"}`
	trailingOverCap := `{"name":"ok"}` + strings.Repeat(" ", maxSurveyDocBytes)

	rejectCases := []struct {
		name    string
		viaFile bool
		args    []string
		body    string
		wantErr string
	}{
		{"create file trailing object", true, []string{"survey", "create", "--study", itoa(st)}, "{\"name\":\"First\"}\n{\"name\":\"Second\"}", "after the document"},
		{"create stdin trailing token", false, []string{"survey", "create", "--study", itoa(st)}, `{"name":"First"} bogus`, "after the document"},
		{"edit stdin trailing object", false, []string{"survey", "edit", itoa(seedID)}, `{"name":"Overwrite"}{}`, "after the document"},
		{"create file over cap", true, []string{"survey", "create", "--study", itoa(st)}, overCap, "larger than"},
		{"edit stdin over cap", false, []string{"survey", "edit", itoa(seedID)}, overCap, "larger than"},
		{"create stdin trailing whitespace over cap", false, []string{"survey", "create", "--study", itoa(st)}, trailingOverCap, "larger than"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.viaFile {
				_, _, err = cli(t, dbPath, append(tc.args, "--file", writeDoc(t, tc.body))...)
			} else {
				_, _, err = cliStdin(t, strings.NewReader(tc.body), dbPath, append(tc.args, "--file", "-")...)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}

	gotSeed, getErr := store.Surveys().GetSurvey(context.Background(), seedID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if gotSeed.Name != "Original" {
		t.Fatalf("rejected edit changed survey name to %q, want %q", gotSeed.Name, "Original")
	}

	atCap := `{"name":"` + strings.Repeat("a", maxSurveyDocBytes-len(wrapper)) + `"}`
	if _, _, createErr := cli(t, dbPath, "survey", "create", "--study", itoa(st), "--file", writeDoc(t, atCap)); createErr != nil {
		t.Fatalf("document at exact maxSurveyDocBytes rejected: %v", createErr)
	}
	if _, _, wsErr := cliStdin(t, strings.NewReader("{\"name\":\"TrailingWS\"}\n  \t "), dbPath, "survey", "create", "--study", itoa(st), "--file", "-"); wsErr != nil {
		t.Fatalf("document with trailing whitespace rejected: %v", wsErr)
	}

	list, listErr := store.Surveys().ListSurveys(context.Background(), 1)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(list) != 3 {
		t.Fatalf("stored surveys = %d, want 3 (Original + atCap + TrailingWS)", len(list))
	}
}

// TestSurveyCreateNaiveDateNamesRegionTimezone pins the one thing
// definitionFromDocument still does that the shared codec cannot:
// wire the CLI's own parseInstant(s, region) into DefinitionFromDocument, so
// a naive datetime's rejection names the study's region and its configured
// zone -- the hint an author needs to fix the value. Region 1 is set to
// America/Los_Angeles below (seedRegion alone leaves the region with no
// timezone, which the assertion below could not distinguish from a bug that
// dropped the region entirely).
func TestSurveyCreateNaiveDateNamesRegionTimezone(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if err := store.Regions().SetLocalFields(context.Background(), 1,
		regions.LocalFields{Timezone: "America/Los_Angeles"}, time.Now()); err != nil {
		t.Fatalf("SetLocalFields: %v", err)
	}
	st := createStudy(t, dbPath)
	naiveDoc := `{"name":"x","start_date":"2026-09-01T00:00:00","end_date":"2026-09-02T00:00:00"}`
	_, _, err := cli(t, dbPath, "survey", "create", "--study", itoa(st), "--file", writeDoc(t, naiveDoc))
	if err == nil {
		t.Fatal("naive start_date accepted")
	}
	for _, want := range []string{"explicit offset", "region 1", "America/Los_Angeles"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
	list, err := store.Surveys().ListSurveys(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("rejected document persisted %d surveys", len(list))
	}
}

func TestSurveyShowEditRoundTrip(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	st := createStudy(t, dbPath)
	id := createSurvey(t, dbPath, st, surveyDoc)

	shown, _, err := cli(t, dbPath, "survey", "show", itoa(id))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err = json.Unmarshal([]byte(shown), &doc); err != nil {
		t.Fatalf("show is not JSON: %v\n%s", err, shown)
	}
	for _, k := range []string{"id", "study", "created_at", "updated_at", "available", "questions"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("show output missing %q", k)
		}
	}
	before, err := store.Surveys().GetSurvey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// Feed show's output straight back through edit via stdin: an identity
	// round trip must leave the survey unchanged.
	stdout, _, err := cliStdin(t, strings.NewReader(shown), dbPath, "survey", "edit", itoa(id), "--file", "-")
	if err != nil {
		t.Fatalf("edit from show output: %v (%s)", err, stdout)
	}
	roundTripped, err := store.Surveys().GetSurvey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	assertSurveyRoundTrips(t, before, roundTripped)

	edited := strings.Replace(shown, `"Rider satisfaction"`, `"Renamed"`, 1)
	if _, _, err = cliStdin(t, strings.NewReader(edited), dbPath, "survey", "edit", itoa(id), "--file", "-"); err != nil {
		t.Fatal(err)
	}
	after, err := store.Surveys().GetSurvey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Name != "Renamed" || len(after.Questions) != 2 {
		t.Errorf("after edit = %+v", after)
	}
}

// assertSurveyRoundTrips checks that after -- produced by feeding show's own
// output straight back through edit -- is unchanged from before on every
// field the authoring document carries. Question ids are asserted
// unchanged too: an identity edit's questions are identical to the stored
// set, so UpdateSurvey never replaces them and the ids riders' stored
// answers reference stay put (design spec 2.13, finding 6).
func assertSurveyRoundTrips(t *testing.T, before, after surveys.Survey) {
	t.Helper()
	if after.Name != before.Name || after.Available != before.Available ||
		after.ShowOnMap != before.ShowOnMap || after.ShowOnStops != before.ShowOnStops ||
		after.AlwaysVisible != before.AlwaysVisible || after.AllowsMultipleResponses != before.AllowsMultipleResponses {
		t.Errorf("round trip changed scalars: before = %+v, after = %+v", before, after)
	}
	if before.StartTime == nil || after.StartTime == nil || !after.StartTime.Equal(*before.StartTime) {
		t.Errorf("StartTime = %v, want %v", after.StartTime, before.StartTime)
	}
	if before.EndTime == nil || after.EndTime == nil || !after.EndTime.Equal(*before.EndTime) {
		t.Errorf("EndTime = %v, want %v", after.EndTime, before.EndTime)
	}
	if !reflect.DeepEqual(after.VisibleStopList, before.VisibleStopList) {
		t.Errorf("VisibleStopList = %v, want %v", after.VisibleStopList, before.VisibleStopList)
	}
	if !reflect.DeepEqual(after.VisibleRouteList, before.VisibleRouteList) {
		t.Errorf("VisibleRouteList = %v, want %v", after.VisibleRouteList, before.VisibleRouteList)
	}
	if len(after.Questions) != len(before.Questions) {
		t.Fatalf("Questions = %d, want %d", len(after.Questions), len(before.Questions))
	}
	for i := range before.Questions {
		if after.Questions[i].Required != before.Questions[i].Required ||
			!surveys.ContentEqual(after.Questions[i].Content, before.Questions[i].Content) {
			t.Errorf("question %d = %+v, want %+v", i, after.Questions[i], before.Questions[i])
		}
		if after.Questions[i].ID != before.Questions[i].ID {
			t.Errorf("question %d id = %d, want unchanged id %d", i, after.Questions[i].ID, before.Questions[i].ID)
		}
	}
}

// TestSurveyEditAndDeleteAfterResponses: responses no longer freeze a
// survey's questions or block its deletion (Postgres parity); a delete
// takes the responses with it.
func TestSurveyEditAndDeleteAfterResponses(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	st := createStudy(t, dbPath)
	id := createSurvey(t, dbPath, st, surveyDoc)
	s, _ := store.Surveys().GetSurvey(context.Background(), id)
	if _, err := store.Surveys().CreateResponse(context.Background(), surveys.NewResponse{
		SurveyID: id, PublicID: "p1", UserIdentifier: "d", Answers: []surveys.Answer{{QuestionID: s.Questions[0].ID, Answer: "Great"}},
	}, s.CreatedAt); err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(surveyDoc, `"Great", "Bad"`, `"Great", "Meh"`, 1)
	if _, _, err := cli(t, dbPath, "survey", "edit", itoa(id), "--file", writeDoc(t, changed)); err != nil {
		t.Fatalf("edit of answered survey's questions: %v", err)
	}
	// A delete that would take responses with it needs --force, and the
	// refusal names the count; nothing is deleted without it.
	_, _, err := cli(t, dbPath, "survey", "delete", itoa(id))
	if err == nil || !strings.Contains(err.Error(), "1 response") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("delete with responses and no --force: err = %v, want a refusal naming the count and --force", err)
	}
	if _, getErr := store.Surveys().GetResponse(context.Background(), "p1"); getErr != nil {
		t.Fatalf("refused delete removed the response: %v", getErr)
	}
	if _, _, err := cli(t, dbPath, "survey", "delete", itoa(id), "--force"); err != nil {
		t.Fatalf("delete with responses and --force: %v", err)
	}
	if _, err := store.Surveys().GetResponse(context.Background(), "p1"); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("response outlived its survey: %v", err)
	}
	if _, _, err := cli(t, dbPath, "survey", "delete", itoa(id), "--force"); err == nil {
		t.Fatal("second delete succeeded")
	}
	// A survey with no responses needs no --force.
	empty := createSurvey(t, dbPath, st, `{"name":"empty"}`)
	if _, _, err := cli(t, dbPath, "survey", "delete", itoa(empty)); err != nil {
		t.Fatalf("delete without responses: %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func parseLine(s, format string, id *int64) (int, error) {
	return fmt.Sscanf(strings.TrimSpace(s), format, id)
}

func TestSurveyResponsesCommand_WritesHeaderRowAndExitsZero(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	st := createStudy(t, dbPath)
	id := createSurvey(t, dbPath, st, surveyDoc)

	stdout, _, err := cli(t, dbPath, "survey", "responses", itoa(id))
	if err != nil {
		t.Fatalf("survey responses: %v", err)
	}
	rows, err := csv.NewReader(strings.NewReader(stdout)).ReadAll()
	if err != nil {
		t.Fatalf("not CSV: %v\n%s", err, stdout)
	}
	wantHeader := "response_id,user_identifier,stop_identifier,stop_latitude,stop_longitude,created_at,updated_at,question_id,question_type,question_label,answer"
	if got := strings.Join(rows[0], ","); got != wantHeader {
		t.Fatalf("header = %s", got)
	}
	if _, _, err := cli(t, dbPath, "survey", "responses", "999"); err == nil {
		t.Error("unknown survey accepted")
	}
}

func TestSurveyResponsesExportKeepsRowsWithSameCreationTimeAcrossPages(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	id := createSurvey(t, dbPath, createStudy(t, dbPath), surveyDoc)
	ctx := context.Background()
	s, err := store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		t.Fatalf("read survey: %v", err)
	}
	const responses = exportPageSize + 1
	for i := range responses {
		responseID := fmt.Sprintf("response-%d", i)
		if _, createErr := store.Surveys().CreateResponse(ctx, surveys.NewResponse{
			SurveyID: id, PublicID: responseID, UserIdentifier: responseID,
			Answers: []surveys.Answer{{QuestionID: s.Questions[0].ID, Answer: "Great"}},
		}, s.CreatedAt); createErr != nil {
			t.Fatalf("create response %d: %v", i, createErr)
		}
	}

	stdout, _, err := cli(t, dbPath, "survey", "responses", itoa(id))
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	rows, err := csv.NewReader(strings.NewReader(stdout)).ReadAll()
	if err != nil || len(rows) != responses+1 {
		t.Fatalf("exported %d rows, want %d: %v", len(rows), responses+1, err)
	}
	for i, row := range rows[1:] {
		if row[0] != fmt.Sprintf("response-%d", i) || row[10] != "Great" {
			t.Fatalf("row %d: id=%q answer=%q, want response-%d with answer Great", i, row[0], row[10], i)
		}
	}
}

func TestSurveyEditDryRun(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	id := createSurvey(t, dbPath, createStudy(t, dbPath), surveyDoc)
	before, err := store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := store.Surveys().CreateResponse(ctx, surveys.NewResponse{
		SurveyID: id, PublicID: "preview-answer", UserIdentifier: "preview-rider",
		Answers: []surveys.Answer{{QuestionID: before.Questions[0].ID, Answer: "Great"}},
	}, before.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}

	doc := surveys.DocumentFromSurvey(before)
	doc.Name = "Revised survey"
	doc.Questions = doc.Questions[1:]
	doc.Questions = append(doc.Questions, surveys.QuestionDocument{Content: surveys.Content{
		Type: surveys.TypeText, LabelText: "What could we improve?",
	}})
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	stdout, _, err := cliStdin(t, strings.NewReader(string(encoded)), dbPath, "survey", "edit", itoa(id), "--file", "-", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		fmt.Sprintf("dry run: survey %d is valid", id),
		fmt.Sprintf("retained question IDs: [%d]", before.Questions[1].ID),
		fmt.Sprintf("removed question IDs: [%d]", before.Questions[0].ID),
		"new questions: 1",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("preview = %q, want %q", stdout, want)
		}
	}
	after, err := store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("preview changed survey: before=%+v after=%+v", before, after)
	}
	gotAnswer, err := store.Surveys().GetResponse(ctx, answer.PublicID)
	if err != nil || !reflect.DeepEqual(gotAnswer.Answers, answer.Answers) {
		t.Fatalf("preview changed the historical response: response=%+v err=%v", gotAnswer, err)
	}
	if _, _, err = cliStdin(t, strings.NewReader(string(encoded)), dbPath, "survey", "edit", itoa(id), "--file", "-"); err != nil {
		t.Fatal(err)
	}
	applied, err := store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Name != doc.Name || len(applied.Questions) != 2 ||
		applied.Questions[0].ID != before.Questions[1].ID || applied.Questions[1].ID <= before.Questions[1].ID {
		t.Fatalf("actual edit disagrees with preview: %+v", applied)
	}
}

func TestSurveyEditDryRunRejectsDuplicateAndForeignQuestionIDs(t *testing.T) {
	t.Parallel()

	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	studyID := createStudy(t, dbPath)
	id := createSurvey(t, dbPath, studyID, surveyDoc)
	otherID := createSurvey(t, dbPath, studyID, surveyDoc)
	ctx := context.Background()
	current, err := store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.Surveys().GetSurvey(ctx, otherID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		invalidID int64
	}{
		{name: "foreign", invalidID: other.Questions[0].ID},
		{name: "duplicate", invalidID: current.Questions[0].ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := surveys.DocumentFromSurvey(current)
			doc.Questions[1].ID = &tc.invalidID
			encoded, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			stdout, _, err := cliStdin(t, strings.NewReader(string(encoded)), dbPath, "survey", "edit", itoa(id), "--file", "-", "--dry-run")
			if !errors.Is(err, surveys.ErrUnknownQuestion) || stdout != "" {
				t.Fatalf("invalid question preview = %q, err = %v", stdout, err)
			}
		})
	}
}

func TestSurveyEditDryRunDoesNotCreateDatabase(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "missing.db")
	_, _, err := cliStdin(t, strings.NewReader(surveyDoc), dbPath, "survey", "edit", "1", "--file", "-", "--dry-run")
	if err == nil {
		t.Fatal("preview unexpectedly found a survey in a missing database")
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview created a database file: stat error = %v", err)
	}
}
