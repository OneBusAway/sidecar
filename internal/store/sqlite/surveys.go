package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

// Error strings from this repo never embed user_identifier, stop
// identifiers, or answers: they are rider data (spec §13) and callers log
// errors verbatim. Ids and counts only.
type surveyRepo struct {
	db *sql.DB
	q  *gen.Queries
}

func studyFromRow(r gen.Study) surveys.Study {
	return surveys.Study{
		ID: r.ID, RegionID: r.RegionID, Name: r.Name, Description: r.Description,
		CreatedAt: unixToTime(r.CreatedAt), UpdatedAt: unixToTime(r.UpdatedAt),
	}
}

// listToNull encodes a targeting list as a JSON array, or NULL for nil
// ("everywhere", design spec 2.11). Validate has already collapsed empty
// to nil, but a caller that skipped it must not store "[]" and have the
// Android client treat the survey as targeting nothing.
func listToNull(in []string) (sql.NullString, error) {
	if len(in) == 0 {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(in)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func nullToList(in sql.NullString) ([]string, error) {
	if !in.Valid {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(in.String), &out); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func surveyFromRow(r gen.Survey) (surveys.Survey, error) {
	stops, err := nullToList(r.VisibleStopList)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("survey %d: visible_stop_list: %w", r.ID, err)
	}
	routes, err := nullToList(r.VisibleRouteList)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("survey %d: visible_route_list: %w", r.ID, err)
	}
	return surveys.Survey{
		ID: r.ID, StudyID: r.StudyID, Name: r.Name, Available: r.Available,
		StartTime: nullUnixToTime(r.StartTime), EndTime: nullUnixToTime(r.EndTime),
		ShowOnMap: r.ShowOnMap, ShowOnStops: r.ShowOnStops, AlwaysVisible: r.AlwaysVisible,
		AllowsMultipleResponses: r.AllowsMultipleResponses,
		RequireStopIDInResponse: r.RequireStopIDInResponse,
		VisibleStopList:         stops, VisibleRouteList: routes,
		CreatedAt: unixToTime(r.CreatedAt), UpdatedAt: unixToTime(r.UpdatedAt),
	}, nil
}

func questionFromRow(r gen.SurveyQuestion) (surveys.Question, error) {
	var c surveys.Content
	if err := json.Unmarshal([]byte(r.Content), &c); err != nil {
		// A row whose content does not parse is a corrupt row, and emitting
		// a half-decoded question would fail the whole region's survey list
		// on iOS (design spec 2.12); refuse the read instead.
		return surveys.Question{}, fmt.Errorf("question %d: content: %w", r.ID, err)
	}
	return surveys.Question{ID: r.ID, Position: r.Position, Required: r.Required, Content: c}, nil
}

func (r *surveyRepo) CreateStudy(ctx context.Context, regionID int64, name, description string, now time.Time) (surveys.Study, error) {
	row, err := r.q.CreateStudy(ctx, gen.CreateStudyParams{RegionID: regionID, Name: name, Description: description, Now: now.Unix()})
	if err != nil {
		return surveys.Study{}, fmt.Errorf("sqlite: create study in region %d: %w", regionID, err)
	}
	return studyFromRow(row), nil
}

func (r *surveyRepo) GetStudy(ctx context.Context, id int64) (surveys.Study, error) {
	row, err := r.q.GetStudy(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Study{}, fmt.Errorf("sqlite: get study %d: %w", id, surveys.ErrNotFound)
		}
		return surveys.Study{}, fmt.Errorf("sqlite: get study %d: %w", id, err)
	}
	return studyFromRow(row), nil
}

// UpdateStudy renames a study with the region as a query condition on the
// UPDATE itself: a study addressed through the wrong region matches zero
// rows, so RETURNING yields sql.ErrNoRows and nothing is written -- the
// region-scoping guarantee is the query, not a Go-side comparison after a
// bare-id load (design spec section 3.2).
func (r *surveyRepo) UpdateStudy(ctx context.Context, regionID, id int64, name, description string, now time.Time) (surveys.Study, error) {
	row, err := r.q.UpdateStudy(ctx, gen.UpdateStudyParams{ID: id, RegionID: regionID, Name: name, Description: description, Now: now.Unix()})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Study{}, fmt.Errorf("sqlite: update study %d (region %d): %w", id, regionID, surveys.ErrNotFound)
		}
		return surveys.Study{}, fmt.Errorf("sqlite: update study %d (region %d): %w", id, regionID, err)
	}
	return studyFromRow(row), nil
}

// PatchStudy reads, merges non-nil fields onto, and updates a study inside one
// immediate write transaction scoped to regionID so concurrent disjoint PATCH
// requests serialize cleanly via _txlock=immediate instead of overwriting each
// other from stale snapshots.
func (r *surveyRepo) PatchStudy(ctx context.Context, regionID, id int64, patch surveys.StudyPatch, now time.Time) (surveys.Study, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return surveys.Study{}, fmt.Errorf("sqlite: patch study %d (region %d): begin tx: %w", id, regionID, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()

	q := r.q.WithTx(tx)
	row, err := q.GetStudyInRegion(ctx, gen.GetStudyInRegionParams{ID: id, RegionID: regionID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Study{}, fmt.Errorf("sqlite: patch study %d (region %d): %w", id, regionID, surveys.ErrNotFound)
		}
		return surveys.Study{}, fmt.Errorf("sqlite: patch study %d (region %d): %w", id, regionID, err)
	}
	if patch.Name != nil {
		row.Name = *patch.Name
	}
	if patch.Description != nil {
		row.Description = *patch.Description
	}
	updated, err := q.UpdateStudy(ctx, gen.UpdateStudyParams{
		ID: id, RegionID: regionID, Name: row.Name, Description: row.Description, Now: now.Unix(),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Study{}, fmt.Errorf("sqlite: patch study %d (region %d): %w", id, regionID, surveys.ErrNotFound)
		}
		return surveys.Study{}, fmt.Errorf("sqlite: patch study %d (region %d): %w", id, regionID, err)
	}
	if err := tx.Commit(); err != nil {
		return surveys.Study{}, fmt.Errorf("sqlite: patch study %d (region %d): commit: %w", id, regionID, err)
	}
	return studyFromRow(updated), nil
}

// DeleteStudy removes the study and, through ON DELETE CASCADE, its
// surveys, their questions and their responses (Postgres parity).
func (r *surveyRepo) DeleteStudy(ctx context.Context, regionID, id int64) error {
	n, err := r.q.DeleteStudy(ctx, gen.DeleteStudyParams{ID: id, RegionID: regionID})
	if err != nil {
		return fmt.Errorf("sqlite: delete study %d (region %d): %w", id, regionID, err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: delete study %d (region %d): %w", id, regionID, surveys.ErrNotFound)
	}
	return nil
}

func (r *surveyRepo) ListStudies(ctx context.Context, regionID int64) ([]surveys.Study, error) {
	rows, err := r.q.ListStudiesByRegion(ctx, regionID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list studies in region %d: %w", regionID, err)
	}
	out := make([]surveys.Study, len(rows))
	for i, row := range rows {
		out[i] = studyFromRow(row)
	}
	return out, nil
}

// surveyParams maps a validated Definition to the column form shared by
// CreateSurvey and UpdateSurvey.
type surveyParams struct {
	start, end    sql.NullInt64
	stops, routes sql.NullString
}

func paramsFromDefinition(def surveys.Definition) (surveyParams, error) {
	if err := surveys.ValidateWindow(def.StartTime, def.EndTime); err != nil {
		return surveyParams{}, err
	}
	stops, err := listToNull(def.VisibleStopList)
	if err != nil {
		return surveyParams{}, err
	}
	routes, err := listToNull(def.VisibleRouteList)
	if err != nil {
		return surveyParams{}, err
	}
	return surveyParams{
		start: timeToNullUnix(def.StartTime), end: timeToNullUnix(def.EndTime),
		stops: stops, routes: routes,
	}, nil
}

// insertQuestions writes defs in document order; position is the 1-based
// index (design spec 2.13). An entry carrying an id is re-inserted under
// that id -- the caller has already proven it belongs to this survey
// (surveys.PlanQuestionEdit) and deleted the old rows -- so a kept question keeps
// the id apps have persisted; an entry without one gets a fresh
// AUTOINCREMENT id.
func insertQuestions(ctx context.Context, q *gen.Queries, surveyID int64, defs []surveys.QuestionDefinition, now int64) error {
	for i, qd := range defs {
		content, err := json.Marshal(qd.Content)
		if err != nil {
			return fmt.Errorf("question %d: %w", i+1, err)
		}
		if qd.ID != nil {
			_, err = q.InsertQuestionWithID(ctx, gen.InsertQuestionWithIDParams{
				ID: *qd.ID, SurveyID: surveyID, Position: int64(i + 1), Required: qd.Required,
				QuestionType: qd.Content.Type, Content: string(content), Now: now,
			})
		} else {
			_, err = q.InsertQuestion(ctx, gen.InsertQuestionParams{
				SurveyID: surveyID, Position: int64(i + 1), Required: qd.Required,
				QuestionType: qd.Content.Type, Content: string(content), Now: now,
			})
		}
		if err != nil {
			return fmt.Errorf("question %d: %w", i+1, err)
		}
	}
	return nil
}

// rejectQuestionIDsOnCreate refuses a create whose document names ids:
// there is nothing to keep yet, and honouring one would collide with, or
// steal, another survey's row.
func rejectQuestionIDsOnCreate(defs []surveys.QuestionDefinition) error {
	for i, qd := range defs {
		if qd.ID != nil {
			return fmt.Errorf("question %d (id %d): %w", i+1, *qd.ID, surveys.ErrUnknownQuestion)
		}
	}
	return nil
}

// studyLoader memoizes GetStudy for the life of one query set (a tx): a
// region's surveys mostly share a study, so a list would otherwise re-read
// the same study row once per survey.
type studyLoader struct {
	q     *gen.Queries
	cache map[int64]surveys.Study
}

func newStudyLoader(q *gen.Queries) *studyLoader {
	return &studyLoader{q: q, cache: make(map[int64]surveys.Study)}
}

func (l *studyLoader) get(ctx context.Context, id int64) (surveys.Study, error) {
	if st, ok := l.cache[id]; ok {
		return st, nil
	}
	row, err := l.q.GetStudy(ctx, id)
	if err != nil {
		return surveys.Study{}, err
	}
	st := studyFromRow(row)
	l.cache[id] = st
	return st, nil
}

// loadQuestions reads a survey's questions in position order.
func loadQuestions(ctx context.Context, q *gen.Queries, surveyID int64) ([]surveys.Question, error) {
	qrows, err := q.ListQuestionsBySurvey(ctx, surveyID)
	if err != nil {
		return nil, fmt.Errorf("questions for survey %d: %w", surveyID, err)
	}
	out := make([]surveys.Question, 0, len(qrows))
	for _, qr := range qrows {
		question, err := questionFromRow(qr)
		if err != nil {
			return nil, err
		}
		out = append(out, question)
	}
	return out, nil
}

// loadSurvey assembles a Survey from its row plus questions and study using
// the given query set (a tx's or the db's).
func loadSurvey(ctx context.Context, q *gen.Queries, row gen.Survey, studies *studyLoader) (surveys.Survey, error) {
	s, err := surveyFromRow(row)
	if err != nil {
		return surveys.Survey{}, err
	}
	if s.Study, err = studies.get(ctx, row.StudyID); err != nil {
		return surveys.Survey{}, fmt.Errorf("study %d for survey %d: %w", row.StudyID, row.ID, err)
	}
	if s.Questions, err = loadQuestions(ctx, q, row.ID); err != nil {
		return surveys.Survey{}, err
	}
	return s, nil
}

// createSurveyTx inserts a survey plus its questions under studyID and
// loads it back with Questions and Study populated. It assumes the caller
// has already established that studyID exists (and, for a region-scoped
// caller, that it is in the right region) -- CreateSurvey and
// CreateSurveyInRegion each do that check their own way before calling
// this, so the two entry points cannot drift on question insertion or on
// populating the returned Survey.Study.
func createSurveyTx(ctx context.Context, q *gen.Queries, studyID int64, def surveys.Definition, now time.Time) (surveys.Survey, error) {
	p, err := paramsFromDefinition(def)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey: %w", err)
	}
	row, err := q.CreateSurvey(ctx, gen.CreateSurveyParams{
		StudyID: studyID, Name: def.Name, Available: def.Available,
		StartTime: p.start, EndTime: p.end,
		ShowOnMap: def.ShowOnMap, ShowOnStops: def.ShowOnStops, AlwaysVisible: def.AlwaysVisible,
		AllowsMultipleResponses: def.AllowsMultipleResponses,
		RequireStopIDInResponse: def.RequireStopIDInResponse,
		VisibleStopList:         p.stops, VisibleRouteList: p.routes, Now: now.Unix(),
	})
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey in study %d: %w", studyID, err)
	}
	if err = insertQuestions(ctx, q, row.ID, def.Questions, now.Unix()); err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey %d: %w", row.ID, err)
	}
	s, err := loadSurvey(ctx, q, row, newStudyLoader(q))
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey: %w", err)
	}
	return s, nil
}

func (r *surveyRepo) CreateSurvey(ctx context.Context, studyID int64, def surveys.Definition, now time.Time) (surveys.Survey, error) {
	if err := rejectQuestionIDsOnCreate(def.Questions); err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey: %w", err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey: begin tx: %w", err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)

	if _, err = q.GetStudy(ctx, studyID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Survey{}, fmt.Errorf("sqlite: create survey in study %d: %w", studyID, surveys.ErrNotFound)
		}
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey in study %d: %w", studyID, err)
	}
	s, err := createSurveyTx(ctx, q, studyID, def, now)
	if err != nil {
		return surveys.Survey{}, err
	}
	if err := tx.Commit(); err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey: commit: %w", err)
	}
	return s, nil
}

// CreateSurveyInRegion is CreateSurvey with the study's region as a JOIN
// condition on the very first statement in the transaction: a study_id
// that arrived in a request body but belongs to another region -- or does
// not exist at all -- is ErrNotFound before anything is written (design
// spec section 3.2). It shares createSurveyTx with CreateSurvey so the two
// entry points cannot drift on question insertion or Study population.
func (r *surveyRepo) CreateSurveyInRegion(ctx context.Context, regionID, studyID int64, def surveys.Definition, now time.Time) (surveys.Survey, error) {
	if err := rejectQuestionIDsOnCreate(def.Questions); err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey: %w", err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey in region %d: begin tx: %w", regionID, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)

	if _, err = q.GetStudyInRegion(ctx, gen.GetStudyInRegionParams{ID: studyID, RegionID: regionID}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Survey{}, fmt.Errorf("sqlite: create survey in study %d (region %d): %w", studyID, regionID, surveys.ErrNotFound)
		}
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey in study %d (region %d): %w", studyID, regionID, err)
	}
	s, err := createSurveyTx(ctx, q, studyID, def, now)
	if err != nil {
		return surveys.Survey{}, err
	}
	if err := tx.Commit(); err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: create survey in region %d: commit: %w", regionID, err)
	}
	return s, nil
}

func (r *surveyRepo) GetSurvey(ctx context.Context, id int64) (surveys.Survey, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: get survey %d: begin tx: %w", id, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)
	row, err := q.GetSurvey(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Survey{}, fmt.Errorf("sqlite: get survey %d: %w", id, surveys.ErrNotFound)
		}
		return surveys.Survey{}, fmt.Errorf("sqlite: get survey %d: %w", id, err)
	}
	s, err := loadSurvey(ctx, q, row, newStudyLoader(q))
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: get survey: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: get survey %d: commit: %w", id, err)
	}
	return s, nil
}

// listSurveys runs the row query inside one read transaction and loads
// each survey's questions and study, so a list is a consistent snapshot
// (design spec 3.3).
func loadSurveysInTx(ctx context.Context, q *gen.Queries, op string, regionID int64, srows []gen.Survey) ([]surveys.Survey, error) {
	studies := newStudyLoader(q)
	out := make([]surveys.Survey, 0, len(srows))
	for _, row := range srows {
		s, err := loadSurvey(ctx, q, row, studies)
		if err != nil {
			return nil, fmt.Errorf("sqlite: %s in region %d: %w", op, regionID, err)
		}
		out = append(out, s)
	}
	return out, nil
}

func (r *surveyRepo) listSurveys(ctx context.Context, op string, regionID int64, rows func(*gen.Queries) ([]gen.Survey, error)) ([]surveys.Survey, error) {
	return readTx(ctx, r.db, r.q, fmt.Sprintf("%s in region %d", op, regionID), func(q *gen.Queries) ([]surveys.Survey, error) {
		srows, err := rows(q)
		if err != nil {
			return nil, fmt.Errorf("sqlite: %s in region %d: %w", op, regionID, err)
		}
		return loadSurveysInTx(ctx, q, op, regionID, srows)
	})
}

func (r *surveyRepo) ListSurveys(ctx context.Context, regionID int64) ([]surveys.Survey, error) {
	return r.listSurveys(ctx, "list surveys", regionID, func(q *gen.Queries) ([]gen.Survey, error) {
		return q.ListSurveysByRegion(ctx, regionID)
	})
}

func (r *surveyRepo) ListSurveysWithCounts(ctx context.Context, regionID int64) ([]surveys.SurveyWithCount, error) {
	return readTx(ctx, r.db, r.q, fmt.Sprintf("list surveys with counts in region %d", regionID), func(q *gen.Queries) ([]surveys.SurveyWithCount, error) {
		srows, err := q.ListSurveysByRegion(ctx, regionID)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list surveys in region %d: %w", regionID, err)
		}
		list, err := loadSurveysInTx(ctx, q, "list surveys", regionID, srows)
		if err != nil {
			return nil, err
		}
		out := make([]surveys.SurveyWithCount, 0, len(list))
		for _, s := range list {
			n, countErr := countResponsesWith(ctx, q, s.ID)
			if countErr != nil {
				return nil, countErr
			}
			out = append(out, surveys.SurveyWithCount{Survey: s, ResponseCount: n})
		}
		return out, nil
	})
}

func (r *surveyRepo) ListActiveSurveys(ctx context.Context, regionID int64, now time.Time) ([]surveys.Survey, error) {
	return r.listSurveys(ctx, "list active surveys", regionID, func(q *gen.Queries) ([]gen.Survey, error) {
		return q.ListActiveSurveysByRegion(ctx, gen.ListActiveSurveysByRegionParams{RegionID: regionID, Now: now.Unix()})
	})
}

// UpdateSurvey rewrites the scalars unconditionally. Questions are replaced
// wholesale only when they differ from the stored set; an edit whose
// questions are unchanged never touches them, so ids survive a scalar-only
// edit. Responses do not freeze the questions (Postgres parity): each
// stored answer snapshots its question's label and type, and a question the
// document keeps by id is re-inserted under that id, so answers that
// reference it still line up. The read and both writes share one immediate
// transaction.
func (r *surveyRepo) UpdateSurvey(ctx context.Context, id int64, def surveys.Definition, now time.Time) (surveys.Survey, error) {
	p, err := paramsFromDefinition(def)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: %w", id, err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: begin tx: %w", id, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)

	current, err := q.GetSurvey(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: %w", id, surveys.ErrNotFound)
		}
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: %w", id, err)
	}
	// The question set is replaced (delete all, insert in document order --
	// a kept question is re-inserted under the id the document names,
	// migration design spec §2.7) only when the document's questions differ
	// from the stored set -- never when they are identical, so a
	// scalar-only edit (or a document that happens to reproduce the same
	// questions) never renumbers ids.
	stored, err := loadSurvey(ctx, q, current, newStudyLoader(q))
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey: %w", err)
	}
	questionPlan, err := surveys.PlanQuestionEdit(stored.Questions, def.Questions)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: %w", id, err)
	}
	row, err := q.UpdateSurvey(ctx, gen.UpdateSurveyParams{
		ID: id, Name: def.Name, Available: def.Available,
		StartTime: p.start, EndTime: p.end,
		ShowOnMap: def.ShowOnMap, ShowOnStops: def.ShowOnStops, AlwaysVisible: def.AlwaysVisible,
		AllowsMultipleResponses: def.AllowsMultipleResponses,
		RequireStopIDInResponse: def.RequireStopIDInResponse,
		VisibleStopList:         p.stops, VisibleRouteList: p.routes, Now: now.Unix(),
	})
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: %w", id, err)
	}
	if questionPlan.Changed {
		if err = q.DeleteQuestionsForSurvey(ctx, id); err != nil {
			return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: delete questions: %w", id, err)
		}
		if err = insertQuestions(ctx, q, id, def.Questions, now.Unix()); err != nil {
			return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: %w", id, err)
		}
	}
	// The study cannot change on an edit and the questions were just read
	// (or just written), so the result is the updated row plus what this
	// transaction already holds -- no second read under the write lock.
	s, err := surveyFromRow(row)
	if err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey: %w", err)
	}
	s.Study = stored.Study
	s.Questions = stored.Questions
	if questionPlan.Changed {
		if s.Questions, err = loadQuestions(ctx, q, id); err != nil {
			return surveys.Survey{}, fmt.Errorf("sqlite: update survey: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return surveys.Survey{}, fmt.Errorf("sqlite: update survey %d: commit: %w", id, err)
	}
	return s, nil
}

// DeleteSurvey removes the survey with its questions and responses
// (ON DELETE CASCADE; Postgres parity).
func (r *surveyRepo) DeleteSurvey(ctx context.Context, id int64) error {
	return deleteSurvey(ctx, r.q, id)
}

func deleteSurvey(ctx context.Context, q *gen.Queries, id int64) error {
	affected, err := q.DeleteSurvey(ctx, id)
	if err != nil {
		return fmt.Errorf("sqlite: delete survey %d: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("sqlite: delete survey %d: %w", id, surveys.ErrNotFound)
	}
	return nil
}

// DeleteSurveyIfEmpty checks for responses and deletes under the same
// immediate SQLite write transaction, so a rider cannot insert a response
// between the count and the cascading delete.
func (r *surveyRepo) DeleteSurveyIfEmpty(ctx context.Context, id int64) (int64, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sqlite: delete empty survey %d: begin tx: %w", id, err)
	}
	//nolint:errcheck // rollback is a documented no-op after a successful commit
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)
	n, err := countResponsesWith(ctx, q, id)
	if err != nil || n != 0 {
		return n, err
	}
	if err := deleteSurvey(ctx, q, id); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("sqlite: delete empty survey %d: commit: %w", id, err)
	}
	return 0, nil
}

func countResponsesWith(ctx context.Context, q *gen.Queries, surveyID int64) (int64, error) {
	n, err := q.CountResponsesForSurvey(ctx, surveyID)
	if err != nil {
		return 0, fmt.Errorf("sqlite: count responses for survey %d: %w", surveyID, err)
	}
	return n, nil
}

func (r *surveyRepo) CountResponses(ctx context.Context, surveyID int64) (int64, error) {
	return countResponsesWith(ctx, r.q, surveyID)
}

func (r *surveyRepo) DailyResponseCounts(ctx context.Context, surveyID int64, boundaries []time.Time) ([]int64, error) {
	if len(boundaries) < 2 {
		return []int64{}, nil
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("sqlite: daily responses for survey %d: begin tx: %w", surveyID, err)
	}
	//nolint:errcheck // rollback after commit is a no-op.
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)
	counts := make([]int64, len(boundaries)-1)
	for i := range counts {
		n, err := q.CountSurveyResponsesInWindow(ctx, gen.CountSurveyResponsesInWindowParams{
			SurveyID: surveyID, StartAt: boundaries[i].Unix(), EndAt: boundaries[i+1].Unix(),
		})
		if err != nil {
			return nil, fmt.Errorf("sqlite: daily responses for survey %d: %w", surveyID, err)
		}
		counts[i] = n
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sqlite: daily responses for survey %d: commit: %w", surveyID, err)
	}
	return counts, nil
}

func (r *surveyRepo) CountResponsesByUser(ctx context.Context, surveyID int64, userIdentifier string) (int64, error) {
	n, err := r.q.CountResponsesForSurveyByUser(ctx, gen.CountResponsesForSurveyByUserParams{
		SurveyID: surveyID, UserIdentifier: userIdentifier,
	})
	if err != nil {
		return 0, fmt.Errorf("sqlite: count rider responses for survey %d: %w", surveyID, err)
	}
	return n, nil
}

func floatToNull(v *float64) sql.NullFloat64 {
	if v == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *v, Valid: true}
}

func nullToFloat(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func encodeAnswers(in []surveys.Answer) (string, error) {
	if in == nil {
		in = []surveys.Answer{}
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func responseFromRow(r gen.SurveyResponse) (surveys.Response, error) {
	var answers []surveys.Answer
	if err := json.Unmarshal([]byte(r.Answers), &answers); err != nil {
		return surveys.Response{}, fmt.Errorf("response %d: answers: %w", r.ID, err)
	}
	if answers == nil { // the column is never NULL, but "null" or "[]" both mean none
		answers = []surveys.Answer{}
	}
	return surveys.Response{
		ID: r.ID, SurveyID: r.SurveyID, PublicID: r.PublicID, UserIdentifier: r.UserIdentifier,
		StopIdentifier: r.StopIdentifier.String,
		StopLatitude:   nullToFloat(r.StopLatitude), StopLongitude: nullToFloat(r.StopLongitude),
		Answers:   answers,
		CreatedAt: unixToTime(r.CreatedAt), UpdatedAt: unixToTime(r.UpdatedAt),
	}, nil
}

// CreateResponse checks survey existence and inserts the response in one
// transaction: without it, the insert's foreign key would be the only
// thing stopping a response from attaching to a survey deleted between the
// check and the insert, and that failure is a raw driver error, not
// surveys.ErrNotFound -- sharing a transaction keeps the interface's
// ErrNotFound contract true without string-matching an FK violation.
func (r *surveyRepo) CreateResponse(ctx context.Context, in surveys.NewResponse, now time.Time) (surveys.Response, error) {
	return r.createResponse(ctx, in, now, 0)
}

// CreateResponseCapped is CreateResponse with an atomic per-rider cap. With
// the store's _txlock=immediate DSN the transaction holds the write lock
// from BEGIN, so one rider's existing responses are counted inside the
// write transaction and a concurrent create from the same user waits on
// busy_timeout rather than racing past the cap (design spec 2.6).
func (r *surveyRepo) CreateResponseCapped(ctx context.Context, in surveys.NewResponse, now time.Time, maxPerRider int64) (surveys.Response, error) {
	return r.createResponse(ctx, in, now, maxPerRider)
}

func (r *surveyRepo) createResponse(ctx context.Context, in surveys.NewResponse, now time.Time, maxPerRider int64) (surveys.Response, error) {
	answers, err := encodeAnswers(in.Answers)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: %w", in.SurveyID, err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: begin tx: %w", in.SurveyID, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)

	if _, err = q.GetSurvey(ctx, in.SurveyID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: %w", in.SurveyID, surveys.ErrNotFound)
		}
		return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: %w", in.SurveyID, err)
	}
	// Atomic per-rider cap: count inside the write transaction (write lock
	// already held) so concurrent creates from the same user serialize and
	// cannot both pass a check outside it. Nothing is inserted on rejection.
	if maxPerRider > 0 {
		n, countErr := q.CountResponsesForSurveyByUser(ctx, gen.CountResponsesForSurveyByUserParams{
			SurveyID: in.SurveyID, UserIdentifier: in.UserIdentifier,
		})
		if countErr != nil {
			return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: count rider responses: %w", in.SurveyID, countErr)
		}
		if n >= maxPerRider {
			return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: %w", in.SurveyID, surveys.ErrTooManyResponses)
		}
	}
	stop := sql.NullString{}
	if in.StopIdentifier != "" {
		stop = sql.NullString{String: in.StopIdentifier, Valid: true}
	}
	row, err := q.CreateResponse(ctx, gen.CreateResponseParams{
		SurveyID: in.SurveyID, PublicID: in.PublicID, UserIdentifier: in.UserIdentifier,
		StopIdentifier: stop, StopLatitude: floatToNull(in.StopLatitude), StopLongitude: floatToNull(in.StopLongitude),
		Answers: answers, Now: now.Unix(),
	})
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: %w", in.SurveyID, err)
	}
	out, err := responseFromRow(row)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: create response: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: create response for survey %d: commit: %w", in.SurveyID, err)
	}
	return out, nil
}

func (r *surveyRepo) GetResponse(ctx context.Context, publicID string) (surveys.Response, error) {
	row, err := r.q.GetResponseByPublicID(ctx, publicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Response{}, fmt.Errorf("sqlite: get response: %w", surveys.ErrNotFound)
		}
		return surveys.Response{}, fmt.Errorf("sqlite: get response: %w", err)
	}
	out, err := responseFromRow(row)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: get response: %w", err)
	}
	return out, nil
}

// GetResponseInRegion resolves a response through its survey's study's
// region in a single query (survey_responses -> surveys -> studies), so a
// response reached through another region's survey is ErrNotFound just
// like an unknown public id (design spec section 3.2).
func (r *surveyRepo) GetResponseInRegion(ctx context.Context, regionID int64, publicID string) (surveys.Response, error) {
	row, err := r.q.GetResponseByPublicIDInRegion(ctx, gen.GetResponseByPublicIDInRegionParams{PublicID: publicID, RegionID: regionID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Response{}, fmt.Errorf("sqlite: get response (region %d): %w", regionID, surveys.ErrNotFound)
		}
		return surveys.Response{}, fmt.Errorf("sqlite: get response (region %d): %w", regionID, err)
	}
	out, err := responseFromRow(row)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: get response (region %d): %w", regionID, err)
	}
	return out, nil
}

// AmendResponse is a read-merge-write inside one write transaction. With
// the store's _txlock=immediate DSN the transaction holds the write lock
// from BEGIN, so a concurrent amend waits on busy_timeout rather than
// failing after its read with SQLITE_BUSY_SNAPSHOT (design spec 2.6).
func (r *surveyRepo) AmendResponse(ctx context.Context, publicID string, incoming []surveys.Answer, now time.Time) (surveys.Response, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: amend response: begin tx: %w", err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)

	current, err := q.GetResponseByPublicID(ctx, publicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.Response{}, fmt.Errorf("sqlite: amend response: %w", surveys.ErrNotFound)
		}
		return surveys.Response{}, fmt.Errorf("sqlite: amend response: %w", err)
	}
	stored, err := responseFromRow(current)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: amend response: %w", err)
	}
	merged := surveys.MergeAnswers(stored.Answers, incoming)
	if len(merged) > surveys.MaxAnswers {
		// The survey id rides in the error text so the handler's log line
		// can name which survey is being pushed past the cap (design spec
		// 4.5) without a second read.
		return surveys.Response{}, fmt.Errorf("sqlite: amend response %d for survey %d: %w", stored.ID, stored.SurveyID, surveys.ErrTooManyAnswers)
	}
	encoded, err := encodeAnswers(merged)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: amend response %d: %w", stored.ID, err)
	}
	row, err := q.UpdateResponseAnswers(ctx, gen.UpdateResponseAnswersParams{PublicID: publicID, Answers: encoded, Now: now.Unix()})
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: amend response %d: %w", stored.ID, err)
	}
	out, err := responseFromRow(row)
	if err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: amend response: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return surveys.Response{}, fmt.Errorf("sqlite: amend response %d: commit: %w", stored.ID, err)
	}
	return out, nil
}

func decodeSurveyResponses(op string, surveyID int64, rows []gen.SurveyResponse) ([]surveys.Response, error) {
	out := make([]surveys.Response, 0, len(rows))
	for _, row := range rows {
		resp, err := responseFromRow(row)
		if err != nil {
			return nil, fmt.Errorf("sqlite: %s for survey %d: %w", op, surveyID, err)
		}
		out = append(out, resp)
	}
	return out, nil
}

func listResponsesPageWith(ctx context.Context, q *gen.Queries, surveyID int64, after surveys.ResponseCursor, limit int) ([]surveys.Response, error) {
	afterCreated := after.CreatedAtUnix
	if !after.Started() {
		// created_at is epoch seconds, never negative: -1 admits every row.
		afterCreated = -1
	}
	rows, err := q.ListResponsesBySurveyPage(ctx, gen.ListResponsesBySurveyPageParams{
		SurveyID: surveyID, AfterCreatedAt: afterCreated, AfterID: after.ID, MaxRows: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list responses page for survey %d: %w", surveyID, err)
	}
	return decodeSurveyResponses("list responses page", surveyID, rows)
}

// ListResponsesPageWithCount returns one bounded page of ListResponses
// paired with the survey's total response count from one read transaction.
func (r *surveyRepo) ListResponsesPageWithCount(ctx context.Context, surveyID int64, after surveys.ResponseCursor, limit int) ([]surveys.Response, int64, error) {
	return r.listResponsesWithCount(ctx, surveyID, func(q *gen.Queries) ([]surveys.Response, error) {
		return listResponsesPageWith(ctx, q, surveyID, after, limit)
	})
}

func (r *surveyRepo) ListResponses(ctx context.Context, surveyID int64) ([]surveys.Response, error) {
	rows, err := r.q.ListResponsesBySurvey(ctx, surveyID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list responses for survey %d: %w", surveyID, err)
	}
	return decodeSurveyResponses("list responses", surveyID, rows)
}

func listResponsesOffsetWith(ctx context.Context, q *gen.Queries, surveyID int64, limit, offset int) ([]surveys.Response, error) {
	rows, err := q.ListResponsesBySurveyOffset(ctx, gen.ListResponsesBySurveyOffsetParams{
		SurveyID: surveyID, MaxRows: int64(limit), SkipRows: int64(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list responses offset page for survey %d: %w", surveyID, err)
	}
	return decodeSurveyResponses("list responses offset page", surveyID, rows)
}

// ListResponsesOffsetWithCount returns one offset page in ListResponses' order
// paired with the survey's total response count from one read transaction.
func (r *surveyRepo) ListResponsesOffsetWithCount(ctx context.Context, surveyID int64, limit, offset int) ([]surveys.Response, int64, error) {
	return r.listResponsesWithCount(ctx, surveyID, func(q *gen.Queries) ([]surveys.Response, error) {
		return listResponsesOffsetWith(ctx, q, surveyID, limit, offset)
	})
}

func (r *surveyRepo) listResponsesWithCount(ctx context.Context, surveyID int64, fetch func(*gen.Queries) ([]surveys.Response, error)) ([]surveys.Response, int64, error) {
	type res struct {
		list  []surveys.Response
		total int64
	}
	got, err := readTx(ctx, r.db, r.q, fmt.Sprintf("list responses with count for survey %d", surveyID), func(q *gen.Queries) (res, error) {
		total, err := countResponsesWith(ctx, q, surveyID)
		if err != nil {
			return res{}, err
		}
		list, err := fetch(q)
		if err != nil {
			return res{}, err
		}
		return res{list: list, total: total}, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return got.list, got.total, nil
}

func (r *surveyRepo) ResponseCoverage(ctx context.Context, regionID, surveyID int64) (surveys.ResponseCoverage, error) {
	return readTx(ctx, r.db, r.q, fmt.Sprintf("response coverage for survey %d", surveyID), func(q *gen.Queries) (surveys.ResponseCoverage, error) {
		_, err := q.SurveyIDInRegion(ctx, gen.SurveyIDInRegionParams{RegionID: regionID, SurveyID: surveyID})
		if errors.Is(err, sql.ErrNoRows) {
			return surveys.ResponseCoverage{}, surveys.ErrNotFound
		}
		if err != nil {
			return surveys.ResponseCoverage{}, fmt.Errorf("sqlite: scope survey %d for response coverage: %w", surveyID, err)
		}
		total, err := countResponsesWith(ctx, q, surveyID)
		if err != nil {
			return surveys.ResponseCoverage{}, err
		}
		rows, err := q.CountAnswersBySurveyQuestion(ctx, surveyID)
		if err != nil {
			return surveys.ResponseCoverage{}, fmt.Errorf("sqlite: count answers by survey %d question: %w", surveyID, err)
		}
		out := surveys.ResponseCoverage{Responses: total, Questions: make([]surveys.QuestionCoverage, 0, len(rows))}
		for _, row := range rows {
			out.Questions = append(out.Questions, surveys.QuestionCoverage{QuestionID: row.QuestionID, Answered: row.Answered})
		}
		return out, nil
	})
}

func (r *surveyRepo) ExportResponsesSnapshot(ctx context.Context, surveyID int64, fn func(nextPage func(after surveys.ResponseCursor, limit int) ([]surveys.Response, error)) error) error {
	return readTxErr(ctx, r.db, r.q, fmt.Sprintf("export responses for survey %d", surveyID), func(q *gen.Queries) error {
		return fn(func(after surveys.ResponseCursor, limit int) ([]surveys.Response, error) {
			return listResponsesPageWith(ctx, q, surveyID, after, limit)
		})
	})
}
