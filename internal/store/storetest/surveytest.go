package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

type newSurveyStoreFunc func(*testing.T) (surveys.Repository, regions.Repository)

const (
	deviceID        = "device-1"
	responseID      = "resp-1"
	errWantNotFound = "err = %v, want ErrNotFound"
	timestampsFmt   = "timestamps = %v / %v"
)

// RunSurveyRepository exercises a surveys.Repository against the behavioral
// contract both engines must satisfy. Each subtest gets a fresh store.
func RunSurveyRepository(t *testing.T, newStore newSurveyStoreFunc) {
	t.Helper()
	t.Run("StudyCreateGetList", func(t *testing.T) { testStudyCreateGetList(t, newStore) })
	t.Run("SurveyRoundTrip", func(t *testing.T) { testSurveyRoundTrip(t, newStore) })
	t.Run("SurveyInvalidWindowRejected", func(t *testing.T) { testSurveyInvalidWindow(t, newStore) })
	t.Run("RequireStopIDRoundTrips", func(t *testing.T) { testRequireStopIDRoundTrips(t, newStore) })
	t.Run("SurveyNilListsAndWindow", func(t *testing.T) { testSurveyNilListsAndWindow(t, newStore) })
	t.Run("CreateSurveyUnknownStudy", func(t *testing.T) { testCreateSurveyUnknownStudy(t, newStore) })
	t.Run("ActiveFilter", func(t *testing.T) { testActiveFilter(t, newStore) })
	t.Run("ActiveFilterRegionScoping", func(t *testing.T) { testActiveFilterRegionScoping(t, newStore) })
	t.Run("EndTimeBeyond32Bit", func(t *testing.T) { testSurveyEndTimeBeyond32Bit(t, newStore) })
	t.Run("UpdateReplacesQuestionsWhenNoResponses", func(t *testing.T) { testUpdateReplacesQuestions(t, newStore) })
	t.Run("UpdateKeepsQuestionIDsWhenUnchanged", func(t *testing.T) { testUpdateKeepsQuestionIDsWhenUnchanged(t, newStore) })
	t.Run("UpdatePreservesNamedQuestionIDs", func(t *testing.T) { testUpdatePreservesNamedQuestionIDs(t, newStore) })
	t.Run("UpdateRefusesForeignQuestionID", func(t *testing.T) { testUpdateRefusesForeignQuestionID(t, newStore) })
	t.Run("CreateRefusesQuestionIDs", func(t *testing.T) { testCreateRefusesQuestionIDs(t, newStore) })
	t.Run("UpdateEditsQuestionsAfterResponses", func(t *testing.T) { testUpdateQuestionsAfterResponses(t, newStore) })
	t.Run("UpdateScalarsOnAnsweredSurvey", func(t *testing.T) { testUpdateScalarsOnFrozen(t, newStore) })
	t.Run("DeleteCascadesResponses", func(t *testing.T) { testDeleteCascadesResponses(t, newStore) })
	t.Run("DeleteSurveyIfEmpty", func(t *testing.T) { testDeleteSurveyIfEmpty(t, newStore) })
	t.Run("DeleteSurveyIfEmptyConcurrentResponse", func(t *testing.T) { testDeleteSurveyIfEmptyConcurrentResponse(t, newStore) })
	t.Run("DeleteStudyCascades", func(t *testing.T) { testDeleteStudyCascades(t, newStore) })
	t.Run("DeleteCascadesQuestions", func(t *testing.T) { testDeleteCascadesQuestions(t, newStore) })
	t.Run("ResponseCreateGet", func(t *testing.T) { testResponseCreateGet(t, newStore) })
	t.Run("ResponseCreateUnknownSurvey", func(t *testing.T) { testResponseCreateUnknownSurvey(t, newStore) })
	t.Run("CreateResponseCappedEnforcesPerRiderCap", func(t *testing.T) { testCreateResponseCapped(t, newStore) })
	t.Run("CreateResponseCappedNonPositiveMeansNoCap", func(t *testing.T) { testCreateResponseCappedNoCap(t, newStore) })
	t.Run("CreateResponseCappedUnknownSurvey", func(t *testing.T) { testCreateResponseCappedUnknownSurvey(t, newStore) })
	t.Run("CreateResponseCappedConcurrentSameUser", func(t *testing.T) { testCreateResponseCappedConcurrentSameUser(t, newStore) })
	t.Run("AmendMergesByQuestionID", func(t *testing.T) { testAmendMerges(t, newStore) })
	t.Run("AmendNotFoundAndCap", func(t *testing.T) { testAmendNotFoundAndCap(t, newStore) })
	t.Run("ConcurrentAmendsBothLand", func(t *testing.T) { testConcurrentAmendsBothLand(t, newStore) })
	t.Run("ListResponsesOrdered", func(t *testing.T) { testListResponsesOrdered(t, newStore) })
	t.Run("ListResponsesPageFollowsCursor", func(t *testing.T) { testListResponsesPage(t, newStore) })
	t.Run("ListResponsesOffset", func(t *testing.T) { testListResponsesOffset(t, newStore) })
	t.Run("ListSurveysWithCounts", func(t *testing.T) { testListSurveysWithCounts(t, newStore) })
	t.Run("ExportResponsesSnapshot", func(t *testing.T) { testExportResponsesSnapshot(t, newStore) })
	t.Run("CountResponses", func(t *testing.T) { testCountResponses(t, newStore) })
	t.Run("ResponseCoverageAfterAmend", func(t *testing.T) { testResponseCoverageAfterAmend(t, newStore) })
	t.Run("RadioChoiceCounts", func(t *testing.T) { testRadioChoiceCounts(t, newStore) })
	t.Run("UpdateStudyIsRegionScoped", func(t *testing.T) { testUpdateStudyRegionScoped(t, newStore) })
	t.Run("PatchStudyPreservesAndConcurrentDisjoint", func(t *testing.T) { testPatchStudy(t, newStore) })
	t.Run("CreateSurveyInRegionRejectsForeignStudy", func(t *testing.T) { testCreateSurveyInRegion(t, newStore) })
	t.Run("GetResponseInRegionIsScoped", func(t *testing.T) { testGetResponseInRegion(t, newStore) })
	t.Run("CountResponsesByUser", func(t *testing.T) { testCountResponsesByUser(t, newStore) })
}

// testCountResponsesByUser backs the per-rider response cap (SC-09).
func testCountResponsesByUser(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	study := seedStudy(t, repo, regionRepo, 1)
	a := mustCreateSurvey(t, repo, study.ID, surveyDef("a"))
	b := mustCreateSurvey(t, repo, study.ID, surveyDef("b"))
	for i, in := range []surveys.NewResponse{
		{SurveyID: a.ID, UserIdentifier: "rider-1"},
		{SurveyID: a.ID, UserIdentifier: "rider-1"},
		{SurveyID: a.ID, UserIdentifier: "rider-2"},
		{SurveyID: b.ID, UserIdentifier: "rider-1"},
	} {
		in.PublicID = fmt.Sprintf("pub-%d", i)
		if _, err := repo.CreateResponse(ctx, in, base); err != nil {
			t.Fatalf("CreateResponse %d: %v", i, err)
		}
	}
	for _, tc := range []struct {
		survey int64
		user   string
		want   int64
	}{{a.ID, "rider-1", 2}, {a.ID, "rider-2", 1}, {b.ID, "rider-1", 1}, {b.ID, "rider-2", 0}} {
		if got, err := repo.CountResponsesByUser(ctx, tc.survey, tc.user); err != nil || got != tc.want {
			t.Errorf("CountResponsesByUser(%d, %s) = %d, %v; want %d", tc.survey, tc.user, got, err, tc.want)
		}
	}
}

func surveyDef(name string) surveys.Definition {
	return surveys.Definition{
		Name: name, Available: true, ShowOnStops: true,
		VisibleStopList: []string{"1_570", "1_578"},
		Questions: []surveys.QuestionDefinition{
			{Required: true, Content: surveys.Content{Type: "radio", LabelText: "Trip?", Options: []string{"Good", "Bad"}}},
			{Content: surveys.Content{Type: "external_survey", LabelText: "More", URL: "https://e.org/s",
				SurveyProvider: "qualtrics", EmbeddedDataFields: []string{"user_id"},
				SDKConfigurationValues: json.RawMessage(`{"a":1}`), ButtonLabel: "sign_up"}},
		},
	}
}

// seedSurveyRegions puts regions 0 and 1 in place for the region-scoping
// subtests below. Region 0 is a real region (Tampa Bay) and deliberately
// holds the "home" data in those tests, so an id-only lookup that forgot
// its region condition would not be saved by a coincidentally-nonzero id.
func seedSurveyRegions(t *testing.T, regs regions.Repository) {
	t.Helper()
	putStoretestRegion(t, regs, 0)
	putStoretestRegion(t, regs, 1)
}

// minimalQuestionContent is the smallest surveys.Content that
// Content.Validate accepts: a plain text question needs only a type and a
// non-blank label.
func minimalQuestionContent(t *testing.T) surveys.Content {
	t.Helper()
	return surveys.Content{Type: surveys.TypeText, LabelText: "Q"}
}

// seedStudy puts a region and a study in place; every survey subtest needs
// both before it can write a survey.
func seedStudy(t *testing.T, repo surveys.Repository, regs regions.Repository, regionID int64) surveys.Study {
	t.Helper()
	putStoretestRegion(t, regs, regionID)
	st, err := repo.CreateStudy(context.Background(), regionID, "Study", "desc", base)
	if err != nil {
		t.Fatalf("CreateStudy: %v", err)
	}
	return st
}

func mustCreateSurvey(t *testing.T, repo surveys.Repository, studyID int64, def surveys.Definition) surveys.Survey {
	t.Helper()
	if err := def.Validate(); err != nil {
		t.Fatalf("definition: %v", err)
	}
	s, err := repo.CreateSurvey(context.Background(), studyID, def, base)
	if err != nil {
		t.Fatalf("CreateSurvey: %v", err)
	}
	return s
}

func testStudyCreateGetList(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regs, 1)
	putStoretestRegion(t, regs, 2)
	a, err := repo.CreateStudy(ctx, 1, "A", "", base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CreateStudy(ctx, 2, "Other region", "", base); err != nil {
		t.Fatal(err)
	}
	b, err := repo.CreateStudy(ctx, 1, "B", "about b", base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetStudy(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := surveys.Study{ID: b.ID, RegionID: 1, Name: "B", Description: "about b", CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GetStudy = %+v, want %+v", got, want)
	}
	list, err := repo.ListStudies(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != a.ID || list[1].ID != b.ID {
		t.Fatalf("ListStudies(1) = %+v, want [A, B] by id", list)
	}
	if _, err := repo.GetStudy(ctx, 999); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("GetStudy(999) "+errWantNotFound, err)
	}
}

func testSurveyRoundTrip(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	def := surveyDef("Rider satisfaction")
	start, end := base.Add(24*time.Hour), base.Add(48*time.Hour)
	def.StartTime, def.EndTime = &start, &end
	def.ShowOnMap, def.AlwaysVisible, def.AllowsMultipleResponses = true, true, true
	def.VisibleRouteList = []string{"1_100"}
	created := mustCreateSurvey(t, repo, st.ID, def)

	got, err := repo.GetSurvey(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertSurveyScalars(t, got, st, start, end)
	assertSurveyQuestions(t, got, def)
	if _, err := repo.GetSurvey(context.Background(), 999); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("GetSurvey(999) "+errWantNotFound, err)
	}
}

// testRequireStopIDRoundTrips: require_stop_id_in_response is stored on
// create, rewritten on update, and read back by Get and both lists; a
// survey that never set it reads false.
func testRequireStopIDRoundTrips(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	plain := mustCreateSurvey(t, repo, st.ID, surveyDef("plain"))
	if plain.RequireStopIDInResponse {
		t.Fatalf("default RequireStopIDInResponse = true, want false")
	}
	def := surveyDef("strict")
	def.RequireStopIDInResponse = true
	created := mustCreateSurvey(t, repo, st.ID, def)
	if !created.RequireStopIDInResponse {
		t.Fatalf("create dropped RequireStopIDInResponse")
	}
	got, err := repo.GetSurvey(ctx, created.ID)
	if err != nil || !got.RequireStopIDInResponse {
		t.Fatalf("GetSurvey = %+v, %v; want RequireStopIDInResponse", got.RequireStopIDInResponse, err)
	}
	for name, list := range map[string]func() ([]surveys.Survey, error){
		"ListSurveys":       func() ([]surveys.Survey, error) { return repo.ListSurveys(ctx, 1) },
		"ListActiveSurveys": func() ([]surveys.Survey, error) { return repo.ListActiveSurveys(ctx, 1, base) },
	} {
		all, listErr := list()
		if listErr != nil {
			t.Fatalf("%s: %v", name, listErr)
		}
		for _, s := range all {
			if s.RequireStopIDInResponse != (s.ID == created.ID) {
				t.Errorf("%s: survey %d RequireStopIDInResponse = %v", name, s.ID, s.RequireStopIDInResponse)
			}
		}
	}
	def.RequireStopIDInResponse = false
	updated, err := repo.UpdateSurvey(ctx, created.ID, def, base.Add(time.Hour))
	if err != nil || updated.RequireStopIDInResponse {
		t.Fatalf("UpdateSurvey = %+v, %v; want RequireStopIDInResponse cleared", updated.RequireStopIDInResponse, err)
	}
	if got, err = repo.GetSurvey(ctx, created.ID); err != nil || got.RequireStopIDInResponse {
		t.Fatalf("after update GetSurvey = %v, %v", got.RequireStopIDInResponse, err)
	}
}

// assertSurveyScalars checks the non-question fields of a survey created
// from surveyDef with a window and every flag set.
func assertSurveyScalars(t *testing.T, got surveys.Survey, st surveys.Study, start, end time.Time) {
	t.Helper()
	if got.Name != "Rider satisfaction" || !got.Available || !got.ShowOnMap || !got.ShowOnStops ||
		!got.AlwaysVisible || !got.AllowsMultipleResponses {
		t.Errorf("scalars = %+v", got)
	}
	if got.StartTime == nil || !got.StartTime.Equal(start) || got.EndTime == nil || !got.EndTime.Equal(end) {
		t.Errorf("window = %v..%v, want %v..%v", got.StartTime, got.EndTime, start, end)
	}
	if !reflect.DeepEqual(got.VisibleStopList, []string{"1_570", "1_578"}) || !reflect.DeepEqual(got.VisibleRouteList, []string{"1_100"}) {
		t.Errorf("lists = %v / %v", got.VisibleStopList, got.VisibleRouteList)
	}
	if got.Study.ID != st.ID || got.Study.Name != "Study" || got.Study.Description != "desc" {
		t.Errorf("Study = %+v, want the seeded study", got.Study)
	}
	if !got.CreatedAt.Equal(base) || got.CreatedAt.Location() != time.UTC {
		t.Errorf("CreatedAt = %v (%v)", got.CreatedAt, got.CreatedAt.Location())
	}
}

// assertSurveyQuestions checks that the stored questions match def's in
// order, content, and the per-type Required rule, with distinct ids.
func assertSurveyQuestions(t *testing.T, got surveys.Survey, def surveys.Definition) {
	t.Helper()
	if len(got.Questions) != 2 {
		t.Fatalf("Questions = %+v, want 2", got.Questions)
	}
	q0, q1 := got.Questions[0], got.Questions[1]
	if q0.Position != 1 || !q0.Required || !surveys.ContentEqual(q0.Content, def.Questions[0].Content) {
		t.Errorf("q0 = %+v", q0)
	}
	if q1.Position != 2 || q1.Required || !surveys.ContentEqual(q1.Content, def.Questions[1].Content) {
		t.Errorf("q1 = %+v (Required must be false for external_survey)", q1)
	}
	if q0.ID == 0 || q1.ID == 0 || q0.ID == q1.ID {
		t.Errorf("question ids = %d, %d", q0.ID, q1.ID)
	}
}

func testSurveyNilListsAndWindow(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	def := surveys.Definition{Name: "Minimal", Available: true}
	created := mustCreateSurvey(t, repo, st.ID, def)
	got, err := repo.GetSurvey(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.VisibleStopList != nil || got.VisibleRouteList != nil {
		t.Errorf("lists = %#v / %#v, want nil", got.VisibleStopList, got.VisibleRouteList)
	}
	if got.StartTime != nil || got.EndTime != nil {
		t.Errorf("window = %v..%v, want nil", got.StartTime, got.EndTime)
	}
	if got.Questions == nil || len(got.Questions) != 0 {
		t.Errorf("Questions = %#v, want empty non-nil", got.Questions)
	}
}

func testCreateSurveyUnknownStudy(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, _ := newStore(t)
	def := surveyDef("x")
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateSurvey(context.Background(), 999, def, base); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf(errWantNotFound, err)
	}
}

// testActiveFilter pins the spec 7.1 window (design spec 2.4): inclusive at
// both bounds, unscheduled always active, unavailable never, ordered by id.
func testActiveFilter(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	start, end := base.Add(time.Hour), base.Add(2*time.Hour)
	windowed := surveys.Definition{Name: "windowed", Available: true, StartTime: &start, EndTime: &end}
	always := surveys.Definition{Name: "always", Available: true}
	off := surveys.Definition{Name: "off", Available: false}
	w := mustCreateSurvey(t, repo, st.ID, windowed)
	a := mustCreateSurvey(t, repo, st.ID, always)
	mustCreateSurvey(t, repo, st.ID, off)

	ids := func(now time.Time) []int64 {
		t.Helper()
		list, err := repo.ListActiveSurveys(context.Background(), 1, now)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]int64, len(list))
		for i, s := range list {
			out[i] = s.ID
			if s.Study.ID != st.ID {
				t.Errorf("survey %d missing Study", s.ID)
			}
		}
		return out
	}
	cases := []struct {
		name string
		now  time.Time
		want []int64
	}{
		{"before start", start.Add(-time.Second), []int64{a.ID}},
		{"at start", start, []int64{w.ID, a.ID}},
		{"inside", start.Add(time.Minute), []int64{w.ID, a.ID}},
		{"at end", end, []int64{w.ID, a.ID}},
		{"after end", end.Add(time.Second), []int64{a.ID}},
	}
	for _, c := range cases {
		if got := ids(c.now); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: ids = %v, want %v", c.name, got, c.want)
		}
	}
	all, err := repo.ListSurveys(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Errorf("ListSurveys = %d surveys, want 3 (authoring sees everything)", len(all))
	}
}

func testActiveFilterRegionScoping(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st1 := seedStudy(t, repo, regs, 1)
	st2 := seedStudy(t, repo, regs, 2)
	mustCreateSurvey(t, repo, st1.ID, surveys.Definition{Name: "r1", Available: true})
	mustCreateSurvey(t, repo, st2.ID, surveys.Definition{Name: "r2", Available: true})
	list, err := repo.ListActiveSurveys(context.Background(), 2, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "r2" {
		t.Fatalf("region 2 list = %+v", list)
	}
	empty, err := repo.ListActiveSurveys(context.Background(), 3, base)
	if err != nil {
		t.Fatal(err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("unknown region list = %#v, want empty non-nil", empty)
	}
}

func testSurveyEndTimeBeyond32Bit(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	start := base
	end := time.Unix(1<<31+1000, 0).UTC()
	s := mustCreateSurvey(t, repo, st.ID, surveys.Definition{Name: "far", Available: true, StartTime: &start, EndTime: &end})
	got, err := repo.GetSurvey(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.EndTime == nil || !got.EndTime.Equal(end) {
		t.Fatalf("EndTime = %v, want %v (a 32-bit column would have truncated)", got.EndTime, end)
	}
}

func testUpdateReplacesQuestions(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	def := surveys.Definition{Name: "v2", Available: false, Questions: []surveys.QuestionDefinition{
		{Content: surveys.Content{Type: "text", LabelText: "Only"}},
	}}
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	got, err := repo.UpdateSurvey(context.Background(), s.ID, def, base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "v2" || got.Available || got.ShowOnStops || got.VisibleStopList != nil {
		t.Errorf("scalars not rewritten: %+v", got)
	}
	if len(got.Questions) != 1 || got.Questions[0].Position != 1 || got.Questions[0].Content.LabelText != "Only" {
		t.Errorf("Questions = %+v, want the one replacement question", got.Questions)
	}
	if !got.UpdatedAt.Equal(base.Add(time.Hour)) || !got.CreatedAt.Equal(base) {
		t.Errorf(timestampsFmt, got.CreatedAt, got.UpdatedAt)
	}
	if _, err := repo.UpdateSurvey(context.Background(), 999, def, base); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("UpdateSurvey(999) err = %v", err)
	}
}

// testUpdateKeepsQuestionIDsWhenUnchanged pins finding 6: even with zero
// responses, an edit whose questions are identical to the stored set (same
// order, required, and content -- only the name differs) must not
// renumber them. Before the fix, UpdateSurvey replaced questions
// unconditionally whenever responses == 0, so this scalar-only edit would
// silently mint new question ids.
func testUpdateKeepsQuestionIDsWhenUnchanged(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	def := surveyDef("v1")
	def.Questions = append(def.Questions, surveys.QuestionDefinition{Content: surveys.Content{
		Type: "external_survey", LabelText: "Continue", URL: "https://example.org",
		SDKConfigurationValues: json.RawMessage(`{"survey":"rider","options":{"lang":"en","mode":"bus"}}`),
	}})
	s := mustCreateSurvey(t, repo, st.ID, def)
	def.Name = "renamed"
	// A JSON editor can reorder object keys on save.
	def.Questions[len(def.Questions)-1].Content.SDKConfigurationValues = json.RawMessage(`{"options":{"mode":"bus","lang":"en"},"survey":"rider"}`)
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	got, err := repo.UpdateSurvey(context.Background(), s.ID, def, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("scalar-only edit with no responses: %v", err)
	}
	if got.Name != "renamed" {
		t.Errorf("Name = %q, want renamed", got.Name)
	}
	if len(got.Questions) != len(s.Questions) {
		t.Fatalf("Questions = %+v, want %d unchanged questions", got.Questions, len(s.Questions))
	}
	for i, q := range got.Questions {
		if q.ID != s.Questions[i].ID {
			t.Errorf("question %d id = %d, want unchanged id %d", i, q.ID, s.Questions[i].ID)
		}
	}
}

// testUpdatePreservesNamedQuestionIDs is migration design spec section
// 2.7: an edit that changes one question, adds another, drops a third, and
// names the kept ids keeps them; the new question gets a fresh id; order
// follows the document.
func testUpdatePreservesNamedQuestionIDs(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1")) // two questions
	keep, drop := s.Questions[0].ID, s.Questions[1].ID

	def := surveyDef("v2")
	edited := def.Questions[0]
	edited.ID = &keep
	edited.Content.Options = []string{"Good", "Bad", "Ugly"}
	added := surveys.QuestionDefinition{Content: surveys.Content{Type: surveys.TypeText, LabelText: "Anything else?"}}
	def.Questions = []surveys.QuestionDefinition{added, edited}
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	got, err := repo.UpdateSurvey(context.Background(), s.ID, def, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("UpdateSurvey: %v", err)
	}
	if len(got.Questions) != 2 {
		t.Fatalf("Questions = %+v, want 2", got.Questions)
	}
	if got.Questions[0].ID == keep || got.Questions[0].ID == drop || got.Questions[0].Position != 1 {
		t.Errorf("new question = %+v, want a fresh id at position 1", got.Questions[0])
	}
	if got.Questions[1].ID != keep || got.Questions[1].Position != 2 ||
		!reflect.DeepEqual(got.Questions[1].Content.Options, []string{"Good", "Bad", "Ugly"}) {
		t.Errorf("kept question = %+v, want id %d at position 2 with the edited options", got.Questions[1], keep)
	}
	reread, err := repo.GetSurvey(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reread.Questions, got.Questions) {
		t.Errorf("GetSurvey questions = %+v, want %+v", reread.Questions, got.Questions)
	}
}

// testUpdateRefusesForeignQuestionID pins the guard: an id that is not this
// survey's -- another survey's, one that does not exist, or this survey's
// own named twice -- is surveys.ErrUnknownQuestion, and nothing is written.
func testUpdateRefusesForeignQuestionID(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	a := mustCreateSurvey(t, repo, st.ID, surveyDef("a"))
	b := mustCreateSurvey(t, repo, st.ID, surveyDef("b"))

	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"another survey's question", b.Questions[0].ID},
		{"no such question", 999999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := surveyDef("a")
			def.Questions[0].ID = &tc.id
			if err := def.Validate(); err != nil {
				t.Fatal(err)
			}
			_, err := repo.UpdateSurvey(context.Background(), a.ID, def, base.Add(time.Hour))
			if !errors.Is(err, surveys.ErrUnknownQuestion) {
				t.Fatalf("err = %v, want ErrUnknownQuestion", err)
			}
		})
	}
	t.Run("duplicate id", func(t *testing.T) {
		def := surveyDef("a")
		id := a.Questions[0].ID
		def.Questions[0].ID, def.Questions[1].ID = &id, &id
		if err := def.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.UpdateSurvey(context.Background(), a.ID, def, base.Add(time.Hour)); !errors.Is(err, surveys.ErrUnknownQuestion) {
			t.Fatalf("err = %v, want ErrUnknownQuestion", err)
		}
	})
	got, err := repo.GetSurvey(context.Background(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Questions, a.Questions) {
		t.Errorf("a refused edit changed the questions: %+v", got.Questions)
	}
}

// testCreateRefusesQuestionIDs pins the other half: ids are server-owned,
// so a create that names one is refused by both create entry points rather
// than colliding with, or stealing, an existing row.
func testCreateRefusesQuestionIDs(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	def := surveyDef("c")
	id := int64(5)
	def.Questions[0].ID = &id
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateSurvey(context.Background(), st.ID, def, base); !errors.Is(err, surveys.ErrUnknownQuestion) {
		t.Errorf("CreateSurvey err = %v, want ErrUnknownQuestion", err)
	}
	if _, err := repo.CreateSurveyInRegion(context.Background(), 1, st.ID, def, base); !errors.Is(err, surveys.ErrUnknownQuestion) {
		t.Errorf("CreateSurveyInRegion err = %v, want ErrUnknownQuestion", err)
	}
}

func answerFor(id int64, text string) surveys.Answer {
	return surveys.Answer{QuestionID: id, QuestionType: "text", QuestionLabel: "q", Answer: text}
}

func mustCreateResponse(t *testing.T, repo surveys.Repository, surveyID int64, publicID string, answers ...surveys.Answer) surveys.Response {
	t.Helper()
	r, err := repo.CreateResponse(context.Background(), surveys.NewResponse{
		SurveyID: surveyID, PublicID: publicID, UserIdentifier: deviceID, Answers: answers,
	}, base)
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}
	return r
}

// testUpdateQuestionsAfterResponses: questions can be added, edited,
// reordered and removed after responses exist (Postgres parity). A kept
// question keeps its id, and the stored responses are untouched -- each
// answer snapshots its question's label and type, so history stays
// readable whatever the survey looks like now.
func testUpdateQuestionsAfterResponses(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	answered := answerFor(s.Questions[0].ID, "Good")
	mustCreateResponse(t, repo, s.ID, responseID, answered)

	// Edit the first question's options, drop the second, add a new one
	// ahead of the kept one.
	def := surveyDef("v1")
	kept := s.Questions[0].ID
	def.Questions = []surveys.QuestionDefinition{
		{Content: surveys.Content{Type: "text", LabelText: "brand new"}},
		{ID: &kept, Required: def.Questions[0].Required, Content: def.Questions[0].Content},
	}
	def.Questions[1].Content.Options = []string{"Good", "Meh"}
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	got, err := repo.UpdateSurvey(context.Background(), s.ID, def, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("edit questions of an answered survey: %v", err)
	}
	if len(got.Questions) != 2 || got.Questions[1].ID != kept || got.Questions[0].ID == kept {
		t.Fatalf("questions = %+v, want [new, kept id %d]", got.Questions, kept)
	}
	if !reflect.DeepEqual(got.Questions[1].Content.Options, []string{"Good", "Meh"}) {
		t.Errorf("kept question options = %v", got.Questions[1].Content.Options)
	}
	resp, err := repo.GetResponse(context.Background(), responseID)
	if err != nil {
		t.Fatalf("response after question edit: %v", err)
	}
	if !reflect.DeepEqual(resp.Answers, []surveys.Answer{answered}) {
		t.Errorf("stored answers changed: %+v, want %+v", resp.Answers, answered)
	}
}

func testUpdateScalarsOnFrozen(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	mustCreateResponse(t, repo, s.ID, responseID, answerFor(s.Questions[0].ID, "Good"))
	def := surveyDef("renamed")
	def.Available = false
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	got, err := repo.UpdateSurvey(context.Background(), s.ID, def, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("scalar-only edit of a frozen survey: %v", err)
	}
	if got.Name != "renamed" || got.Available {
		t.Errorf("scalars = %+v", got)
	}
	if got.Questions[0].ID != s.Questions[0].ID || got.Questions[1].ID != s.Questions[1].ID {
		t.Errorf("question ids changed on a scalar-only edit: %+v vs %+v", got.Questions, s.Questions)
	}
}

// testDeleteCascadesResponses: a survey with responses deletes, taking its
// responses with it (Postgres parity).
func testDeleteCascadesResponses(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	other := mustCreateSurvey(t, repo, st.ID, surveyDef("other"))
	mustCreateResponse(t, repo, s.ID, responseID)
	mustCreateResponse(t, repo, other.ID, "sibling")
	if err := repo.DeleteSurvey(context.Background(), s.ID); err != nil {
		t.Fatalf("delete survey with responses: %v", err)
	}
	if _, err := repo.GetSurvey(context.Background(), s.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("survey after delete: err = %v", err)
	}
	if _, err := repo.GetResponse(context.Background(), responseID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("response after its survey was deleted: err = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetResponse(context.Background(), "sibling"); err != nil {
		t.Fatalf("sibling survey's response affected: %v", err)
	}
	if err := repo.DeleteSurvey(context.Background(), 999); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("DeleteSurvey(999) err = %v", err)
	}
}

// testDeleteSurveyIfEmpty: a survey with responses is refused and left
// whole, one without is deleted, and a missing one is ErrNotFound. Only the
// survey's own responses count: a sibling's neither block the delete nor go
// with it.
func testDeleteSurveyIfEmpty(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	empty := mustCreateSurvey(t, repo, st.ID, surveyDef("empty"))
	answered := mustCreateSurvey(t, repo, st.ID, surveyDef("answered"))
	mustCreateResponse(t, repo, answered.ID, "a")
	mustCreateResponse(t, repo, answered.ID, "b")

	assertAnsweredIntact := func(when string) {
		t.Helper()
		if got, err := repo.GetSurvey(ctx, answered.ID); err != nil || !reflect.DeepEqual(got, answered) {
			t.Fatalf("answered survey %s = %+v, %v; want it unchanged", when, got, err)
		}
		if n, err := repo.CountResponses(ctx, answered.ID); err != nil || n != 2 {
			t.Fatalf("answered survey's responses %s = %d, %v; want 2", when, n, err)
		}
	}

	if n, err := repo.DeleteSurveyIfEmpty(ctx, answered.ID); err != nil || n != 2 {
		t.Fatalf("DeleteSurveyIfEmpty(answered) = %d, %v; want 2 responses and no error", n, err)
	}
	assertAnsweredIntact("after a refused delete")

	if n, err := repo.DeleteSurveyIfEmpty(ctx, empty.ID); err != nil || n != 0 {
		t.Fatalf("DeleteSurveyIfEmpty(empty) = %d, %v; want 0 responses and no error", n, err)
	}
	if _, err := repo.GetSurvey(ctx, empty.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("empty survey after delete: "+errWantNotFound, err)
	}
	assertAnsweredIntact("after its sibling was deleted")

	for name, id := range map[string]int64{"already deleted": empty.ID, "never existed": 999} {
		if n, err := repo.DeleteSurveyIfEmpty(ctx, id); !errors.Is(err, surveys.ErrNotFound) || n != 0 {
			t.Errorf("DeleteSurveyIfEmpty(%s) = %d, %v; want 0 and ErrNotFound", name, n, err)
		}
	}
}

// testDeleteSurveyIfEmptyConcurrentResponse pins that the count and the
// delete are atomic with respect to response creation: when a rider answers
// while the survey is being deleted, either the response is stored and the
// delete refused, or the survey is gone and the response refused. An
// accepted response is never deleted. One race only rarely interleaves
// badly, so it is run for many rounds, each on a fresh survey. Mutation to
// trust this test: count the responses before the write transaction begins
// instead of inside it, and the sqlite adapter fails in nearly every run.
func testDeleteSurveyIfEmptyConcurrentResponse(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)

	const rounds = 200
	for round := range rounds {
		s := mustCreateSurvey(t, repo, st.ID, surveyDef("concurrent"))
		publicID := fmt.Sprintf("pub-%d", round)

		var (
			wg                   sync.WaitGroup
			createErr, deleteErr error
			refusedFor           int64
			start                = make(chan struct{})
		)
		wg.Go(func() {
			<-start
			_, createErr = repo.CreateResponse(ctx, surveys.NewResponse{
				SurveyID: s.ID, PublicID: publicID, UserIdentifier: deviceID,
			}, base)
		})
		wg.Go(func() {
			<-start
			refusedFor, deleteErr = repo.DeleteSurveyIfEmpty(ctx, s.ID)
		})
		close(start)
		wg.Wait()

		if deleteErr != nil {
			t.Fatalf("round %d: DeleteSurveyIfEmpty: %v", round, deleteErr)
		}
		_, surveyErr := repo.GetSurvey(ctx, s.ID)
		_, responseErr := repo.GetResponse(ctx, publicID)
		switch {
		case createErr == nil:
			if refusedFor != 1 || surveyErr != nil || responseErr != nil {
				t.Fatalf("round %d: response accepted, but delete counted %d (want 1), survey err = %v, response err = %v",
					round, refusedFor, surveyErr, responseErr)
			}
		case errors.Is(createErr, surveys.ErrNotFound):
			if refusedFor != 0 || !errors.Is(surveyErr, surveys.ErrNotFound) {
				t.Fatalf("round %d: response refused, but delete counted %d (want 0), survey err = %v, want ErrNotFound",
					round, refusedFor, surveyErr)
			}
		default:
			t.Fatalf("round %d: CreateResponse: %v", round, createErr)
		}
	}
}

// testDeleteStudyCascades: deleting a study removes its surveys, their
// questions and their responses. The region is a query condition, so a
// study addressed through another region is ErrNotFound and nothing goes.
func testDeleteStudyCascades(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	keep, err := repo.CreateStudy(ctx, 1, "keep", "", base)
	if err != nil {
		t.Fatal(err)
	}
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	kept := mustCreateSurvey(t, repo, keep.ID, surveyDef("kept"))
	mustCreateResponse(t, repo, s.ID, responseID)
	mustCreateResponse(t, repo, kept.ID, "kept-response")

	if err := repo.DeleteStudy(ctx, 2, st.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("cross-region DeleteStudy: err = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetStudy(ctx, st.ID); err != nil {
		t.Fatalf("cross-region DeleteStudy removed the study: %v", err)
	}
	if err := repo.DeleteStudy(ctx, 1, st.ID); err != nil {
		t.Fatalf("DeleteStudy: %v", err)
	}
	if _, err := repo.GetStudy(ctx, st.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("study after delete: err = %v", err)
	}
	if _, err := repo.GetSurvey(ctx, s.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("survey after its study was deleted: err = %v", err)
	}
	if _, err := repo.GetResponse(ctx, responseID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("response after its study was deleted: err = %v", err)
	}
	if got, err := repo.GetSurvey(ctx, kept.ID); err != nil || len(got.Questions) != 2 {
		t.Fatalf("other study's survey affected: %+v, %v", got, err)
	}
	if _, err := repo.GetResponse(ctx, "kept-response"); err != nil {
		t.Fatalf("other study's response affected: %v", err)
	}
	if err := repo.DeleteStudy(ctx, 1, st.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("second DeleteStudy: err = %v, want ErrNotFound", err)
	}
}

func testDeleteCascadesQuestions(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	other := mustCreateSurvey(t, repo, st.ID, surveyDef("other"))
	if err := repo.DeleteSurvey(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetSurvey(context.Background(), s.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("after delete err = %v", err)
	}
	got, err := repo.GetSurvey(context.Background(), other.ID)
	if err != nil || len(got.Questions) != 2 {
		t.Fatalf("sibling survey affected: %+v, %v", got, err)
	}
}

func testCountResponses(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	n, err := repo.CountResponses(context.Background(), s.ID)
	if err != nil || n != 0 {
		t.Fatalf("count = %d, %v", n, err)
	}
	mustCreateResponse(t, repo, s.ID, "a")
	mustCreateResponse(t, repo, s.ID, "b")
	if n, err = repo.CountResponses(context.Background(), s.ID); err != nil || n != 2 {
		t.Fatalf("count = %d, %v, want 2", n, err)
	}
}

func testResponseCoverageAfterAmend(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	study := seedStudy(t, repo, regs, 1)
	survey := mustCreateSurvey(t, repo, study.ID, surveyDef("Coverage"))
	first, second := survey.Questions[0].ID, survey.Questions[1].ID

	empty, err := repo.ResponseCoverage(t.Context(), study.RegionID, survey.ID)
	wantEmpty := surveys.ResponseCoverage{Questions: []surveys.QuestionCoverage{{QuestionID: first}, {QuestionID: second}}}
	if err != nil || !reflect.DeepEqual(empty, wantEmpty) {
		t.Fatalf("empty coverage = (%+v, %v), want %+v", empty, err, wantEmpty)
	}

	mustCreateResponse(t, repo, survey.ID, responseID, answerFor(first, "first answer"))
	if _, amendErr := repo.AmendResponse(t.Context(), responseID, []surveys.Answer{
		answerFor(first, ""), answerFor(second, "second answer"),
	}, base.Add(time.Hour)); amendErr != nil {
		t.Fatal(amendErr)
	}

	afterAmend, err := repo.ResponseCoverage(t.Context(), study.RegionID, survey.ID)
	want := surveys.ResponseCoverage{Responses: 1, Questions: []surveys.QuestionCoverage{
		{QuestionID: first}, {QuestionID: second, Answered: 1},
	}}
	if err != nil || !reflect.DeepEqual(afterAmend, want) {
		t.Errorf("amended coverage = (%+v, %v), want %+v", afterAmend, err, want)
	}
}

func testRadioChoiceCounts(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	study := seedStudy(t, repo, regs, 1)
	def := surveys.Definition{Name: "Travel", Questions: []surveys.QuestionDefinition{
		{Content: surveys.Content{Type: surveys.TypeRadio, LabelText: "Mode?", Options: []string{"Bus", "Train"}}},
	}}
	survey := mustCreateSurvey(t, repo, study.ID, def)
	id := survey.Questions[0].ID
	radio := func(choice string) surveys.Answer {
		return surveys.Answer{QuestionID: id, QuestionType: "radio", Answer: choice}
	}
	mustCreateResponse(t, repo, survey.ID, "no-longer-current", radio("Ferry"))
	mustCreateResponse(t, repo, survey.ID, "historical-text", answerFor(id, "Bus"))
	mustCreateResponse(t, repo, survey.ID, "amended", radio("Bus"))
	if _, err := repo.AmendResponse(t.Context(), "amended", []surveys.Answer{radio("Train")}, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := repo.RadioChoiceCounts(t.Context(), study.RegionID, survey.ID)
	want := []surveys.RadioChoiceCount{
		{QuestionID: id, Choice: "Bus", Responses: 0},
		{QuestionID: id, Choice: "Train", Responses: 1},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("RadioChoiceCounts = (%+v, %v), want %+v", got, err, want)
	}
	if _, err := repo.RadioChoiceCounts(t.Context(), 2, survey.ID); !errors.Is(err, surveys.ErrNotFound) {
		t.Errorf("RadioChoiceCounts on a foreign survey: %v, want ErrNotFound", err)
	}
}

func testResponseCreateGet(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	lat, lon := 47.6, -122.3
	in := surveys.NewResponse{
		SurveyID: s.ID, PublicID: "pub-1", UserIdentifier: deviceID,
		StopIdentifier: "1_570", StopLatitude: &lat, StopLongitude: &lon,
		Answers: []surveys.Answer{{QuestionID: s.Questions[0].ID, QuestionType: "radio", QuestionLabel: "Trip?", Answer: "[Bus, Train]"}},
	}
	created, err := repo.CreateResponse(context.Background(), in, base)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetResponse(context.Background(), "pub-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != created.ID || got.SurveyID != s.ID || got.PublicID != "pub-1" || got.UserIdentifier != deviceID ||
		got.StopIdentifier != "1_570" || got.StopLatitude == nil || *got.StopLatitude != lat ||
		got.StopLongitude == nil || *got.StopLongitude != lon {
		t.Errorf("GetResponse = %+v", got)
	}
	if !reflect.DeepEqual(got.Answers, in.Answers) {
		t.Errorf("Answers = %+v, want %+v stored verbatim", got.Answers, in.Answers)
	}
	if !got.CreatedAt.Equal(base) || !got.UpdatedAt.Equal(base) {
		t.Errorf(timestampsFmt, got.CreatedAt, got.UpdatedAt)
	}
	// Absent stop fields round-trip as absent, not zero (Android sends
	// 0.0 coordinates *with no identifier*; the two cases must stay apart).
	bare := mustCreateResponse(t, repo, s.ID, "pub-2")
	gotBare, err := repo.GetResponse(context.Background(), bare.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBare.StopIdentifier != "" || gotBare.StopLatitude != nil || gotBare.StopLongitude != nil {
		t.Errorf("bare response stop fields = %q %v %v, want absent", gotBare.StopIdentifier, gotBare.StopLatitude, gotBare.StopLongitude)
	}
	if gotBare.Answers == nil || len(gotBare.Answers) != 0 {
		t.Errorf("bare Answers = %#v, want empty non-nil", gotBare.Answers)
	}
	if _, err := repo.GetResponse(context.Background(), "nope"); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf("GetResponse(nope) err = %v", err)
	}
}

func testResponseCreateUnknownSurvey(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, _ := newStore(t)
	_, err := repo.CreateResponse(context.Background(), surveys.NewResponse{SurveyID: 999, PublicID: "p", UserIdentifier: "d"}, base)
	if !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf(errWantNotFound, err)
	}
}

// testCreateResponseCapped pins the per-rider cap on creates (SC-09,
// Repository.CreateResponseCapped): a rider already at maxPerRider gets
// ErrTooManyResponses and nothing is stored, while another rider on the
// same survey, and the same rider on another survey, are unaffected. The
// cap is 2, not 1, so "at the cap" is not confused with "has any response".
func testCreateResponseCapped(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("capped"))
	other := mustCreateSurvey(t, repo, st.ID, surveyDef("other"))
	const maxPerRider = 2
	createCapped := func(surveyID int64, publicID, user string) (surveys.Response, error) {
		return repo.CreateResponseCapped(ctx, surveys.NewResponse{
			SurveyID: surveyID, PublicID: publicID, UserIdentifier: user,
		}, base, maxPerRider)
	}

	// The cap counts every stored response, not only those written through
	// CreateResponseCapped: the first goes in uncapped.
	mustCreateResponse(t, repo, s.ID, "first")
	created, err := createCapped(s.ID, "second", deviceID)
	if err != nil {
		t.Fatalf("create under the cap: %v", err)
	}
	if created.SurveyID != s.ID || created.PublicID != "second" || created.UserIdentifier != deviceID || !created.CreatedAt.Equal(base) {
		t.Errorf("created = %+v", created)
	}
	if _, err := repo.GetResponse(ctx, "second"); err != nil {
		t.Fatalf("GetResponse(second): %v", err)
	}

	if _, err := createCapped(s.ID, "third", deviceID); !errors.Is(err, surveys.ErrTooManyResponses) {
		t.Fatalf("create at the cap: err = %v, want ErrTooManyResponses", err)
	}
	if _, err := repo.GetResponse(ctx, "third"); !errors.Is(err, surveys.ErrNotFound) {
		t.Errorf("rejected create was stored: GetResponse(third) err = %v, want ErrNotFound", err)
	}
	if n, err := repo.CountResponsesByUser(ctx, s.ID, deviceID); err != nil || n != maxPerRider {
		t.Errorf("rider's responses = %d, %v; want %d", n, err, maxPerRider)
	}

	// The cap is per rider and per survey.
	if _, err := createCapped(s.ID, "rider-2", "device-2"); err != nil {
		t.Errorf("another rider on the same survey: %v", err)
	}
	if _, err := createCapped(other.ID, "other-survey", deviceID); err != nil {
		t.Errorf("same rider on another survey: %v", err)
	}
}

// testCreateResponseCappedNoCap: maxPerRider <= 0 disables the cap, so a
// rider's creates all land however many responses they already have.
func testCreateResponseCappedNoCap(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	const creates = 3
	for _, maxPerRider := range []int64{0, -1} {
		s := mustCreateSurvey(t, repo, st.ID, surveyDef(fmt.Sprintf("uncapped %d", maxPerRider)))
		for i := range creates {
			_, err := repo.CreateResponseCapped(ctx, surveys.NewResponse{
				SurveyID: s.ID, PublicID: fmt.Sprintf("uncapped%d-%d", maxPerRider, i), UserIdentifier: deviceID,
			}, base, maxPerRider)
			if err != nil {
				t.Fatalf("maxPerRider=%d, create %d: %v", maxPerRider, i, err)
			}
		}
		if n, err := repo.CountResponsesByUser(ctx, s.ID, deviceID); err != nil || n != creates {
			t.Errorf("maxPerRider=%d: rider's responses = %d, %v; want %d", maxPerRider, n, err, creates)
		}
	}
}

// testCreateResponseCappedUnknownSurvey: an unknown survey is ErrNotFound
// whether or not a cap applies -- not a driver error from the insert's
// foreign key.
func testCreateResponseCappedUnknownSurvey(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, _ := newStore(t)
	for _, maxPerRider := range []int64{1, 0} {
		_, err := repo.CreateResponseCapped(context.Background(), surveys.NewResponse{SurveyID: 999, PublicID: "p", UserIdentifier: "d"}, base, maxPerRider)
		if !errors.Is(err, surveys.ErrNotFound) {
			t.Fatalf("maxPerRider=%d: "+errWantNotFound, maxPerRider, err)
		}
	}
}

// testCreateResponseCappedConcurrentSameUser pins the cap's atomicity:
// concurrent creates from one rider with maxPerRider=1 -- exactly one
// succeeds, the rest get ErrTooManyResponses, and one row is stored. A cap
// counted outside the write transaction, or by a count that does not
// serialize with the insert, lets more than one through. One race only
// rarely interleaves badly, so it is run for many rounds, each with a
// fresh rider on the same survey. Mutation to trust this test: count the
// rider's responses before the write transaction begins instead of inside
// it, and the sqlite adapter fails within a run.
func testCreateResponseCappedConcurrentSameUser(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("concurrent"))

	const (
		rounds     = 25
		goroutines = 8
	)
	for round := range rounds {
		rider := fmt.Sprintf("rider-%d", round)
		success, tooMany, others := raceCappedCreates(ctx, repo, s.ID, rider, goroutines)
		if len(others) != 0 {
			t.Fatalf("round %d: unexpected non-cap errors: %v", round, others)
		}
		if success != 1 || tooMany != goroutines-1 {
			t.Fatalf("round %d: successes = %d, ErrTooManyResponses = %d; want 1 and %d", round, success, tooMany, goroutines-1)
		}
		if n, err := repo.CountResponsesByUser(ctx, s.ID, rider); err != nil || n != 1 {
			t.Fatalf("round %d: stored responses for rider = %d, %v; want 1", round, n, err)
		}
	}
}

// raceCappedCreates releases n concurrent CreateResponseCapped calls with
// maxPerRider=1 for one rider at once and tallies how they ended.
func raceCappedCreates(ctx context.Context, repo surveys.Repository, surveyID int64, rider string, n int) (success, tooMany int64, others []error) {
	var (
		wg        sync.WaitGroup
		successes atomic.Int64
		rejected  atomic.Int64
		othersMu  sync.Mutex
		start     = make(chan struct{})
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := repo.CreateResponseCapped(ctx, surveys.NewResponse{
				SurveyID: surveyID, PublicID: fmt.Sprintf("%s-%d", rider, i), UserIdentifier: rider,
			}, base, 1)
			switch {
			case err == nil:
				successes.Add(1)
			case errors.Is(err, surveys.ErrTooManyResponses):
				rejected.Add(1)
			default:
				othersMu.Lock()
				others = append(others, err)
				othersMu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	return successes.Load(), rejected.Load(), others
}

func testAmendMerges(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	mustCreateResponse(t, repo, s.ID, "pub-1", answerFor(1, "a"), answerFor(2, "b"))
	got, err := repo.AmendResponse(context.Background(), "pub-1", []surveys.Answer{answerFor(2, "B"), answerFor(3, "c")}, base.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	want := []surveys.Answer{answerFor(1, "a"), answerFor(2, "B"), answerFor(3, "c")}
	if !reflect.DeepEqual(got.Answers, want) {
		t.Fatalf("Answers = %+v, want %+v", got.Answers, want)
	}
	if !got.UpdatedAt.Equal(base.Add(time.Minute)) || !got.CreatedAt.Equal(base) {
		t.Errorf(timestampsFmt, got.CreatedAt, got.UpdatedAt)
	}
	// An empty amend is a no-op that still bumps updated_at (design spec 4.4).
	again, err := repo.AmendResponse(context.Background(), "pub-1", nil, base.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Answers, want) || !again.UpdatedAt.Equal(base.Add(2*time.Minute)) {
		t.Errorf("empty amend = %+v", again)
	}
}

func testAmendNotFoundAndCap(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	if _, err := repo.AmendResponse(context.Background(), "nope", []surveys.Answer{answerFor(1, "a")}, base); !errors.Is(err, surveys.ErrNotFound) {
		t.Fatalf(errWantNotFound, err)
	}
	stored := make([]surveys.Answer, surveys.MaxAnswers)
	for i := range stored {
		stored[i] = answerFor(int64(i+1), "x")
	}
	mustCreateResponse(t, repo, s.ID, "full", stored...)
	if _, err := repo.AmendResponse(context.Background(), "full", []surveys.Answer{answerFor(1, "replaced")}, base); err != nil {
		t.Fatalf("replacing within the cap: %v", err)
	}
	_, err := repo.AmendResponse(context.Background(), "full", []surveys.Answer{answerFor(surveys.MaxAnswers+1, "new")}, base)
	if !errors.Is(err, surveys.ErrTooManyAnswers) {
		t.Fatalf("err = %v, want ErrTooManyAnswers", err)
	}
}

// testConcurrentAmendsBothLand is the reason sqlite.Open sets
// _txlock=immediate (design spec 2.6, 3.2): two amends racing on one row
// must both succeed and both be visible. Mutation to trust this test:
// remove _txlock=immediate from the DSN and it fails with SQLITE_BUSY.
func testConcurrentAmendsBothLand(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	const attempts = 25
	for i := range attempts {
		repo, regs := newStore(t)
		st := seedStudy(t, repo, regs, 1)
		s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
		mustCreateResponse(t, repo, s.ID, "pub-1", answerFor(1, "hero"))

		var errA, errB error
		start := make(chan struct{})
		done := make(chan struct{}, 2)
		go func() {
			<-start
			_, errA = repo.AmendResponse(context.Background(), "pub-1", []surveys.Answer{answerFor(2, "a")}, base)
			done <- struct{}{}
		}()
		go func() {
			<-start
			_, errB = repo.AmendResponse(context.Background(), "pub-1", []surveys.Answer{answerFor(3, "b")}, base)
			done <- struct{}{}
		}()
		close(start)
		<-done
		<-done
		if errA != nil || errB != nil {
			t.Fatalf("attempt %d: concurrent amends must both succeed: a=%v b=%v", i, errA, errB)
		}
		got, err := repo.GetResponse(context.Background(), "pub-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Answers) != 3 {
			t.Fatalf("attempt %d: answers = %+v, want hero + both amends (lost update)", i, got.Answers)
		}
	}
}

func testListResponsesOrdered(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("v1"))
	other := mustCreateSurvey(t, repo, st.ID, surveyDef("other"))
	later, err := repo.CreateResponse(context.Background(), surveys.NewResponse{SurveyID: s.ID, PublicID: "later", UserIdentifier: "d"}, base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	earlier := mustCreateResponse(t, repo, s.ID, "earlier")
	mustCreateResponse(t, repo, other.ID, "elsewhere")
	list, err := repo.ListResponses(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != earlier.ID || list[1].ID != later.ID {
		t.Fatalf("ListResponses = %+v, want [earlier, later] by created_at", list)
	}
}

// testListResponsesPage pins the bounded read (SC-21): ListResponses'
// (created_at, id) order, resumed strictly after a cursor -- including a
// later-created row with a lower id, which an id-only cursor would skip.
func testListResponsesPage(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("paged"))
	later, err := repo.CreateResponse(ctx, surveys.NewResponse{SurveyID: s.ID, PublicID: "later", UserIdentifier: "d"}, base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	a := mustCreateResponse(t, repo, s.ID, "a")
	b := mustCreateResponse(t, repo, s.ID, "b")
	page, total, err := repo.ListResponsesPageWithCount(ctx, s.ID, surveys.ResponseCursor{}, 2)
	if err != nil || total != 3 || len(page) != 2 || page[0].ID != a.ID || page[1].ID != b.ID {
		t.Fatalf("first page = (%+v, %d, %v); want ([a b], 3)", page, total, err)
	}
	page, total, err = repo.ListResponsesPageWithCount(ctx, s.ID, surveys.CursorAfter(page[1]), 2)
	if err != nil || total != 3 || len(page) != 1 || page[0].ID != later.ID {
		t.Fatalf("second page = (%+v, %d, %v); want ([later], 3)", page, total, err)
	}
}

func testListSurveysWithCounts(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regs := newStore(t)
	ctx := context.Background()
	st1 := seedStudy(t, repo, regs, 1)
	st2 := seedStudy(t, repo, regs, 2)
	sA := mustCreateSurvey(t, repo, st1.ID, surveyDef("a"))
	sB := mustCreateSurvey(t, repo, st1.ID, surveyDef("b"))
	sOther := mustCreateSurvey(t, repo, st2.ID, surveyDef("other"))
	mustCreateResponse(t, repo, sA.ID, "r1")
	mustCreateResponse(t, repo, sA.ID, "r2")
	mustCreateResponse(t, repo, sOther.ID, "r3")

	got, err := repo.ListSurveysWithCounts(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := repo.ListSurveys(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(plain) || len(got) != 2 {
		t.Fatalf("ListSurveysWithCounts len = %d (ListSurveys = %d), want 2", len(got), len(plain))
	}
	wantCounts := map[int64]int64{sA.ID: 2, sB.ID: 0}
	for i, it := range got {
		if it.Survey.ID != plain[i].ID {
			t.Errorf("order[%d] = %d, want %d (matching ListSurveys)", i, it.Survey.ID, plain[i].ID)
		}
		if it.ResponseCount != wantCounts[it.Survey.ID] {
			t.Errorf("survey %d count = %d, want %d", it.Survey.ID, it.ResponseCount, wantCounts[it.Survey.ID])
		}
	}
	empty, err := repo.ListSurveysWithCounts(ctx, 3)
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListSurveysWithCounts(3) = (%+v, %v); want empty", empty, err)
	}
}

func testExportResponsesSnapshot(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("export-snap"))
	later, err := repo.CreateResponse(ctx, surveys.NewResponse{SurveyID: s.ID, PublicID: "later", UserIdentifier: "d"}, base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	a := mustCreateResponse(t, repo, s.ID, "a")
	b := mustCreateResponse(t, repo, s.ID, "b")

	var p1, p2 []surveys.Response
	err = repo.ExportResponsesSnapshot(ctx, s.ID, func(nextPage func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error {
		var pageErr error
		p1, pageErr = nextPage(surveys.ResponseCursor{}, 2)
		if pageErr != nil {
			return pageErr
		}
		// Write concurrently through a separate repository call before reading page 2.
		if _, wErr := repo.CreateResponse(ctx, surveys.NewResponse{
			SurveyID: s.ID, PublicID: "post-snapshot", UserIdentifier: "post-user",
		}, base.Add(2*time.Hour)); wErr != nil {
			return wErr
		}
		if len(p1) == 2 {
			p2, pageErr = nextPage(surveys.CursorAfter(p1[1]), 2)
			if pageErr != nil {
				return pageErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ExportResponsesSnapshot: %v", err)
	}
	if len(p1) != 2 || p1[0].ID != a.ID || p1[1].ID != b.ID {
		t.Fatalf("first page = %+v; want [a b]", p1)
	}
	if len(p2) != 1 || p2[0].ID != later.ID {
		t.Fatalf("second page = %+v; want only [later] without post-snapshot write", p2)
	}
	_, total, err := repo.ListResponsesPageWithCount(ctx, s.ID, surveys.ResponseCursor{}, 10)
	if err != nil || total != 4 {
		t.Fatalf("post-snapshot total = (%d, %v); want 4", total, err)
	}
}

// testListResponsesOffset: offset pages in ListResponses' (CreatedAt, ID)
// order.
func testListResponsesOffset(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)
	s := mustCreateSurvey(t, repo, st.ID, surveyDef("offset"))
	later, err := repo.CreateResponse(ctx, surveys.NewResponse{SurveyID: s.ID, PublicID: "later", UserIdentifier: "d"}, base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	a := mustCreateResponse(t, repo, s.ID, "a")
	b := mustCreateResponse(t, repo, s.ID, "b")
	other := mustCreateSurvey(t, repo, st.ID, surveyDef("other"))
	mustCreateResponse(t, repo, other.ID, "elsewhere")
	for _, tc := range []struct {
		limit, offset int
		want          []int64
	}{{2, 0, []int64{a.ID, b.ID}}, {2, 1, []int64{b.ID, later.ID}}, {2, 2, []int64{later.ID}}, {2, 3, nil}} {
		page, total, err := repo.ListResponsesOffsetWithCount(ctx, s.ID, tc.limit, tc.offset)
		if err != nil {
			t.Fatal(err)
		}
		if total != 3 {
			t.Fatalf("ListResponsesOffsetWithCount(%d, %d) total = %d, want 3", tc.limit, tc.offset, total)
		}
		var got []int64
		for _, r := range page {
			got = append(got, r.ID)
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("ListResponsesOffsetWithCount(%d, %d) = %v, want %v", tc.limit, tc.offset, got, tc.want)
		}
	}
}

// testUpdateStudyRegionScoped pins design spec 3.2: the region is a query
// condition on the update itself, so a study addressed through the wrong
// region is ErrNotFound and the row is left untouched, not merely refused
// after a Go-side comparison.
func testUpdateStudyRegionScoped(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	seedSurveyRegions(t, regionRepo) // reuse this file's existing seeder

	inA, err := repo.CreateStudy(ctx, 0, "A", "first", base)
	if err != nil {
		t.Fatalf("CreateStudy: %v", err)
	}
	at := base.Add(time.Hour)
	updated, err := repo.UpdateStudy(ctx, 0, inA.ID, "A2", "second", at)
	if err != nil {
		t.Fatalf("UpdateStudy: %v", err)
	}
	if updated.Name != "A2" || updated.Description != "second" {
		t.Errorf("updated = %+v, want A2/second", updated)
	}
	if !updated.UpdatedAt.Equal(at) {
		t.Errorf("UpdatedAt = %v, want %v", updated.UpdatedAt, at)
	}
	if !updated.CreatedAt.Equal(base) {
		t.Errorf("CreatedAt moved: %v, want %v", updated.CreatedAt, base)
	}

	// The same study, addressed through the wrong region, must not update
	// and must not report success.
	if _, updateErr := repo.UpdateStudy(ctx, 1, inA.ID, "hijacked", "", at); !errors.Is(updateErr, surveys.ErrNotFound) {
		t.Fatalf("cross-region UpdateStudy: err = %v, want ErrNotFound", updateErr)
	}
	after, err := repo.GetStudy(ctx, inA.ID)
	if err != nil {
		t.Fatalf("GetStudy: %v", err)
	}
	if after.Name != "A2" {
		t.Errorf("a refused update still wrote: name = %q", after.Name)
	}
}

// testCreateSurveyInRegion pins design spec 3.2 for a body-borne id: the
// study's region is a JOIN condition on the create, so a study_id from
// another region -- exactly what POST /regions/1/surveys {"study_id":
// <region 0's>} would send -- is ErrNotFound and writes nothing.
func testCreateSurveyInRegion(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	seedSurveyRegions(t, regionRepo)

	studyA, err := repo.CreateStudy(ctx, 0, "A", "", base)
	if err != nil {
		t.Fatalf("CreateStudy: %v", err)
	}
	def := surveys.Definition{
		Name: "Ride quality", Available: true,
		Questions: []surveys.QuestionDefinition{{Content: minimalQuestionContent(t)}},
	}

	created, err := repo.CreateSurveyInRegion(ctx, 0, studyA.ID, def, base)
	if err != nil {
		t.Fatalf("CreateSurveyInRegion: %v", err)
	}
	if created.StudyID != studyA.ID {
		t.Errorf("StudyID = %d, want %d", created.StudyID, studyA.ID)
	}

	// A study_id from another region is ErrNotFound, decided by the join --
	// this is what stops POST /regions/1/surveys {"study_id": <region 0's>}.
	if _, createErr := repo.CreateSurveyInRegion(ctx, 1, studyA.ID, def, base); !errors.Is(createErr, surveys.ErrNotFound) {
		t.Errorf("foreign study: err = %v, want ErrNotFound", createErr)
	}
	if _, createErr := repo.CreateSurveyInRegion(ctx, 0, 99999, def, base); !errors.Is(createErr, surveys.ErrNotFound) {
		t.Errorf("unknown study: err = %v, want ErrNotFound", createErr)
	}
	list, err := repo.ListSurveys(ctx, 1)
	if err != nil {
		t.Fatalf("ListSurveys: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("region 1 gained %d surveys from a refused create", len(list))
	}
}

// testGetResponseInRegion pins design spec 3.2 for a response reached
// through its survey's study's region in a single query.
func testGetResponseInRegion(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	seedSurveyRegions(t, regionRepo)

	study, err := repo.CreateStudy(ctx, 0, "A", "", base)
	if err != nil {
		t.Fatalf("CreateStudy: %v", err)
	}
	survey, err := repo.CreateSurvey(ctx, study.ID, surveys.Definition{
		Name: "s", Available: true,
		Questions: []surveys.QuestionDefinition{{Content: minimalQuestionContent(t)}},
	}, base)
	if err != nil {
		t.Fatalf("CreateSurvey: %v", err)
	}
	resp, err := repo.CreateResponse(ctx, surveys.NewResponse{
		SurveyID: survey.ID, PublicID: "pub-1", UserIdentifier: "rider-1",
	}, base)
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}

	got, err := repo.GetResponseInRegion(ctx, 0, "pub-1")
	if err != nil {
		t.Fatalf("GetResponseInRegion: %v", err)
	}
	if got.ID != resp.ID || got.UserIdentifier != "rider-1" {
		t.Errorf("got = %+v, want response %d", got, resp.ID)
	}
	// Reaching a response through another region's survey is the case the
	// handler tests mirror at the HTTP layer.
	if _, getErr := repo.GetResponseInRegion(ctx, 1, "pub-1"); !errors.Is(getErr, surveys.ErrNotFound) {
		t.Errorf("across regions: err = %v, want ErrNotFound", getErr)
	}
	if _, getErr := repo.GetResponseInRegion(ctx, 0, "nope"); !errors.Is(getErr, surveys.ErrNotFound) {
		t.Errorf("unknown public id: err = %v, want ErrNotFound", getErr)
	}
}

func testPatchStudy(t *testing.T, newStore newSurveyStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	seedSurveyRegions(t, regionRepo)

	inA, err := repo.CreateStudy(ctx, 0, "Initial", "keep-desc", base)
	if err != nil {
		t.Fatalf("CreateStudy: %v", err)
	}
	if _, pErr := repo.PatchStudy(ctx, 1, inA.ID, surveys.StudyPatch{Name: strPtr("Hijack")}, base); !errors.Is(pErr, surveys.ErrNotFound) {
		t.Fatalf("cross-region PatchStudy err = %v, want ErrNotFound", pErr)
	}
	got, err := repo.PatchStudy(ctx, 0, inA.ID, surveys.StudyPatch{Name: strPtr("Renamed")}, base.Add(time.Minute))
	if err != nil {
		t.Fatalf("PatchStudy name only: %v", err)
	}
	if got.Name != "Renamed" || got.Description != "keep-desc" {
		t.Fatalf("after name patch = %+v, want Renamed / keep-desc", got)
	}
	if got, err = repo.PatchStudy(ctx, 0, inA.ID, surveys.StudyPatch{Description: strPtr("")}, base.Add(2*time.Minute)); err != nil || got.Name != "Renamed" || got.Description != "" {
		t.Fatalf("after empty description patch = %+v, err=%v", got, err)
	}

	const rounds = 25
	for round := range rounds {
		wantName := fmt.Sprintf("Study-%d", round)
		wantDesc := fmt.Sprintf("Description-%d", round)
		at := base.Add(time.Duration(round+3) * time.Minute)
		if rErr := runConcurrently(
			func() error {
				_, pErr := repo.PatchStudy(ctx, 0, inA.ID, surveys.StudyPatch{Name: &wantName}, at)
				return pErr
			},
			func() error {
				_, pErr := repo.PatchStudy(ctx, 0, inA.ID, surveys.StudyPatch{Description: &wantDesc}, at)
				return pErr
			},
		); rErr != nil {
			t.Fatalf("round %d: concurrent PatchStudy: %v", round, rErr)
		}
		stored, gErr := repo.GetStudy(ctx, inA.ID)
		if gErr != nil {
			t.Fatalf("round %d: GetStudy: %v", round, gErr)
		}
		if stored.Name != wantName || stored.Description != wantDesc {
			t.Fatalf("round %d: lost update: got=(name=%q desc=%q), want=(%q %q)",
				round, stored.Name, stored.Description, wantName, wantDesc)
		}
	}
}

// testSurveyInvalidWindow pins SC-05: repository create/update paths validate
// windows at persisted second precision, rejecting sub-second windows within
// one whole second and keeping whole-second-crossing windows valid on reload.
func testSurveyInvalidWindow(t *testing.T, newStore newSurveyStoreFunc) {
	t.Parallel()
	repo, regs := newStore(t)
	ctx := context.Background()
	st := seedStudy(t, repo, regs, 1)

	subStart := base.Add(100 * time.Millisecond)
	subEnd := base.Add(900 * time.Millisecond)
	collapsedDef := surveyDef("subsecond-collapsed")
	collapsedDef.StartTime, collapsedDef.EndTime = &subStart, &subEnd

	if _, err := repo.CreateSurvey(ctx, st.ID, collapsedDef, base); !errors.Is(err, surveys.ErrInvalid) {
		t.Errorf("CreateSurvey(same-second subsecond) err = %v, want surveys.ErrInvalid", err)
	}
	if _, err := repo.CreateSurveyInRegion(ctx, 1, st.ID, collapsedDef, base); !errors.Is(err, surveys.ErrInvalid) {
		t.Errorf("CreateSurveyInRegion(same-second subsecond) err = %v, want surveys.ErrInvalid", err)
	}

	// Half-set or inverted windows via repository callers must also fail.
	halfSet := surveyDef("half-set")
	halfSet.StartTime = &subStart
	if _, err := repo.CreateSurvey(ctx, st.ID, halfSet, base); !errors.Is(err, surveys.ErrInvalid) {
		t.Errorf("CreateSurvey(half-set window) err = %v, want surveys.ErrInvalid", err)
	}

	// Whole-second boundary crossing succeeds and validates cleanly after save.
	crossStart := base.Add(900 * time.Millisecond)
	crossEnd := base.Add(1100 * time.Millisecond)
	crossDef := surveyDef("boundary-crossing")
	crossDef.StartTime, crossDef.EndTime = &crossStart, &crossEnd
	created, err := repo.CreateSurveyInRegion(ctx, 1, st.ID, crossDef, base)
	if err != nil {
		t.Fatalf("CreateSurveyInRegion(crossing whole second): %v", err)
	}
	if winErr := surveys.ValidateWindow(created.StartTime, created.EndTime); winErr != nil {
		t.Fatalf("created survey fails post-save ValidateWindow: %v", winErr)
	}

	// UpdateSurvey rejects sub-second collapse and leaves stored window intact,
	// while accepting a valid crossing window.
	if _, upErr := repo.UpdateSurvey(ctx, created.ID, collapsedDef, base.Add(time.Minute)); !errors.Is(upErr, surveys.ErrInvalid) {
		t.Errorf("UpdateSurvey(same-second subsecond) err = %v, want surveys.ErrInvalid", upErr)
	}
	got, err := repo.GetSurvey(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.StartTime == nil || created.StartTime == nil || !got.StartTime.Equal(*created.StartTime) ||
		got.EndTime == nil || created.EndTime == nil || !got.EndTime.Equal(*created.EndTime) {
		t.Errorf("stored window = (%v, %v) after rejected update, want (%v, %v)",
			got.StartTime, got.EndTime, created.StartTime, created.EndTime)
	}

	shiftStart := base.Add(time.Minute).Add(900 * time.Millisecond)
	shiftEnd := base.Add(time.Minute).Add(1100 * time.Millisecond)
	crossUpdate := surveyDef("boundary-crossing-updated")
	crossUpdate.StartTime, crossUpdate.EndTime = &shiftStart, &shiftEnd
	updated, err := repo.UpdateSurvey(ctx, created.ID, crossUpdate, base.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("UpdateSurvey(crossing whole second): %v", err)
	}
	if winErr := surveys.ValidateWindow(updated.StartTime, updated.EndTime); winErr != nil {
		t.Fatalf("updated survey fails post-save ValidateWindow: %v", winErr)
	}
}
