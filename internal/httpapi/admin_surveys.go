package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

// maxSurveyBody caps a survey authoring document at 256 KB. A survey
// document is questions and copy, not payloads: the largest real document in
// this codebase's fixtures is a few KB, so 256 KB is generous headroom for a
// study with dozens of questions while still refusing the "someone pasted a
// data URI into a question" mistake before it reaches storage.
const maxSurveyBody = 256 << 10

// adminStudyJSON is the study response shape (design spec section 2.13).
// Named adminStudyJSON, not studyJSON: that name already belongs to the
// rider feed's shape in surveys.go, and reusing it here would silently
// shadow the feed's field set for anyone reading this package by name alone.
type adminStudyJSON struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// toAdminStudyJSON renders a stored study for the admin API.
//
// Timestamps use surveys.FormatTime, not formatInstant: every other admin
// family (alerts, regions, ...) keeps formatInstant's plain RFC 3339, but
// the whole survey family formats through surveys.FormatTime instead, since
// GET /surveys/{id} returns surveys.DocumentFromSurvey(s) verbatim and PUT
// accepts that same document back -- the two have to round-trip byte for
// byte, and studies keep the same convention so an author sees one date
// format across the whole family rather than two.
func toAdminStudyJSON(s surveys.Study) adminStudyJSON {
	return adminStudyJSON{
		ID: s.ID, Name: s.Name, Description: s.Description,
		CreatedAt: surveys.FormatTime(s.CreatedAt), UpdatedAt: surveys.FormatTime(s.UpdatedAt),
	}
}

// adminSurveySummaryJSON is one entry of GET /surveys: everything a list
// screen needs, without the questions a detail view (GET /surveys/{id})
// carries. ResponseCount is computed per row (CountResponses), matching
// `sidecar-admin survey list`.
type adminSurveySummaryJSON struct {
	ID                      int64    `json:"id"`
	StudyID                 int64    `json:"study_id"`
	Name                    string   `json:"name"`
	Available               bool     `json:"available"`
	StartDate               *string  `json:"start_date"`
	EndDate                 *string  `json:"end_date"`
	ShowOnMap               bool     `json:"show_on_map"`
	ShowOnStops             bool     `json:"show_on_stops"`
	AlwaysVisible           bool     `json:"always_visible"`
	AllowsMultipleResponses bool     `json:"allows_multiple_responses"`
	RequireStopIDInResponse bool     `json:"require_stop_id_in_response"`
	VisibleStopList         []string `json:"visible_stop_list"`
	VisibleRouteList        []string `json:"visible_route_list"`
	ResponseCount           int64    `json:"response_count"`
	CreatedAt               string   `json:"created_at"`
	UpdatedAt               string   `json:"updated_at"`
}

// toAdminSurveySummaryJSON renders one list entry. See toAdminStudyJSON for
// why timestamps go through surveys.FormatTime rather than formatInstant.
func toAdminSurveySummaryJSON(s surveys.Survey, responseCount int64) adminSurveySummaryJSON {
	out := adminSurveySummaryJSON{
		ID: s.ID, StudyID: s.StudyID, Name: s.Name, Available: s.Available,
		ShowOnMap: s.ShowOnMap, ShowOnStops: s.ShowOnStops, AlwaysVisible: s.AlwaysVisible,
		AllowsMultipleResponses: s.AllowsMultipleResponses,
		RequireStopIDInResponse: s.RequireStopIDInResponse,
		VisibleStopList:         s.VisibleStopList, VisibleRouteList: s.VisibleRouteList,
		ResponseCount: responseCount,
		CreatedAt:     surveys.FormatTime(s.CreatedAt), UpdatedAt: surveys.FormatTime(s.UpdatedAt),
	}
	if s.StartTime != nil {
		v := surveys.FormatTime(*s.StartTime)
		out.StartDate = &v
	}
	if s.EndTime != nil {
		v := surveys.FormatTime(*s.EndTime)
		out.EndDate = &v
	}
	return out
}

// createStudyRequest is the POST /studies body.
type createStudyRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// patchStudyRequest is the PATCH /studies/{id} body. Both fields are
// pointers so an absent field leaves the stored value alone, matching every
// other PATCH in this API.
type patchStudyRequest struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
}

// surveyWriteRequest is the POST and PUT /surveys body: the authoring
// document plus study_id. StudyID is a pointer so "absent" and "0" stay
// distinguishable, and because PUT must REJECT it rather than ignore it --
// design spec section 2.13 gives a survey exactly one study for its whole
// lifetime.
type surveyWriteRequest struct {
	StudyID *int64 `json:"study_id"`
	surveys.Document
}

// rejectServerOwned refuses a write whose body carries one of the
// server-owned keys that round-trip out of GET /surveys/{id}: id, study,
// created_at, updated_at. A client that pipes `show` into `create` (or PUT)
// must be told, not silently obeyed by having the field quietly ignored
// (design spec section 5.2).
func rejectServerOwned(doc surveys.Document) error {
	switch {
	case doc.ID != nil:
		return errors.New("id is server-owned and cannot be set")
	case doc.Study != nil:
		return errors.New("study is server-owned and cannot be set")
	case doc.CreatedAt != "":
		return errors.New("created_at is server-owned and cannot be set")
	case doc.UpdatedAt != "":
		return errors.New("updated_at is server-owned and cannot be set")
	default:
		return nil
	}
}

// adminSurveysHandler serves the authenticated study and survey authoring
// endpoints (design spec section 2.13, section 5.7).
type adminSurveysHandler struct {
	deps Deps
}

// listStudies handles GET /api/admin/v1/regions/{regionId}/studies.
func (h *adminSurveysHandler) listStudies(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	list, err := h.deps.Surveys.ListStudies(r.Context(), region.ID)
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "list studies", err)
		return
	}
	out := make([]adminStudyJSON, 0, len(list))
	for _, s := range list {
		out = append(out, toAdminStudyJSON(s))
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

// createStudy handles POST /api/admin/v1/regions/{regionId}/studies.
func (h *adminSurveysHandler) createStudy(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	var req createStudyRequest
	if err := decodeJSON(w, r, maxAdminBody, &req); err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		// A blank name is a well-formed body that fails domain validation:
		// 422, not 400 (design spec section 5, "Status codes").
		writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity, "name cannot be blank")
		return
	}
	created, err := h.deps.Surveys.CreateStudy(r.Context(), region.ID, name, strings.TrimSpace(req.Description), h.deps.Now())
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "create study", err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/api/admin/v1/regions/%d/studies/%d", region.ID, created.ID))
	writeJSON(w, h.deps.Logger, http.StatusCreated, toAdminStudyJSON(created))
}

// getStudy handles GET /api/admin/v1/regions/{regionId}/studies/{id}.
func (h *adminSurveysHandler) getStudy(w http.ResponseWriter, r *http.Request) {
	st, ok := loadStudy(w, r, h.deps)
	if !ok {
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, toAdminStudyJSON(st))
}

// patchStudy handles PATCH /api/admin/v1/regions/{regionId}/studies/{id}.
// It sends only the supplied fields to PatchStudy so concurrent disjoint
// patches preserve each other atomically.
func (h *adminSurveysHandler) patchStudy(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	current, ok := loadStudy(w, r, h.deps)
	if !ok {
		return
	}
	var req patchStudyRequest
	if err := decodeJSON(w, r, maxAdminBody, &req); err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	var patch surveys.StudyPatch
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity, "name cannot be blank")
			return
		}
		patch.Name = &name
	}
	if req.Description != nil {
		description := strings.TrimSpace(*req.Description)
		patch.Description = &description
	}
	updated, err := h.deps.Surveys.PatchStudy(r.Context(), region.ID, current.ID, patch, h.deps.Now())
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "update study", err)
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, toAdminStudyJSON(updated))
}

// deleteStudy handles DELETE /api/admin/v1/regions/{regionId}/studies/{id}:
// 204, cascading the study's surveys, their questions and their responses
// (Postgres parity). The loader fences by region first, and the delete
// repeats the region as a SQL condition.
func (h *adminSurveysHandler) deleteStudy(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	st, ok := loadStudy(w, r, h.deps)
	if !ok {
		return
	}
	// Counted before the delete for the audit line: once the cascade runs,
	// nothing is left to say what went with it.
	all, err := h.deps.Surveys.ListSurveys(r.Context(), region.ID)
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "list surveys for study delete", err)
		return
	}
	var surveysDeleted, responsesDeleted int64
	for _, s := range all {
		if s.StudyID != st.ID {
			continue
		}
		n, countErr := h.deps.Surveys.CountResponses(r.Context(), s.ID)
		if countErr != nil {
			writeSurveyStoreError(r.Context(), w, h.deps.Logger, "count responses for study delete", countErr)
			return
		}
		surveysDeleted++
		responsesDeleted += n
	}
	if err := h.deps.Surveys.DeleteStudy(r.Context(), region.ID, st.ID); err != nil {
		if errors.Is(err, surveys.ErrNotFound) {
			writeJSONError(w, h.deps.Logger, http.StatusNotFound, "study not found")
			return
		}
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "delete study", err)
		return
	}
	auditDelete(r, h.deps.Logger, "admin: study deleted",
		slog.Int64("region_id", region.ID), slog.Int64("study_id", st.ID),
		slog.Int64("surveys_deleted", surveysDeleted), slog.Int64("responses_deleted", responsesDeleted))
	w.WriteHeader(http.StatusNoContent)
}

// listSurveys handles GET /api/admin/v1/regions/{regionId}/surveys.
func (h *adminSurveysHandler) listSurveys(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	filter, err := parseSurveyCatalogFilter(r.URL.Query())
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	list, err := h.deps.Surveys.ListSurveysWithCounts(r.Context(), region.ID)
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "list surveys", err)
		return
	}
	now := h.deps.Now()
	out := make([]adminSurveySummaryJSON, 0, len(list))
	for _, it := range list {
		if filter.matches(it.Survey, now) {
			out = append(out, toAdminSurveySummaryJSON(it.Survey, it.ResponseCount))
		}
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

// definitionFromRequest converts an authoring document into a validated
// Definition, reading its dates against the request's region.
//
// The region only ever supplies the timezone named in a parse error --
// parseInstantJSON still requires an explicit UTC offset, so nothing is
// interpreted in the region's zone. It exists so POST and PUT cannot drift
// on how a document's dates are read.
func definitionFromRequest(doc surveys.Document, region regions.Region) (surveys.Definition, error) {
	return surveys.DefinitionFromDocument(doc, func(s string) (time.Time, error) {
		return parseInstantJSON(s, region)
	})
}

// createSurvey handles POST /api/admin/v1/regions/{regionId}/surveys.
//
// The document is decoded strictly (decodeJSONStrict): see json.go for why
// this is the one authoring body in the whole admin API that rejects an
// unknown field rather than ignoring it. study_id resolves through
// CreateSurveyInRegion's own region-scoped guard query, run inside the same
// transaction as the insert, so a study_id
// belonging to another region -- or to no study at all -- is ErrNotFound
// decided in SQL, never a loader-then-compare a later refactor could drop.
func (h *adminSurveysHandler) createSurvey(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	var req surveyWriteRequest
	if err := decodeJSONStrict(w, r, maxSurveyBody, &req); err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	if err := rejectServerOwned(req.Document); err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if req.StudyID == nil {
		writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity, "study_id is required")
		return
	}
	def, err := definitionFromRequest(req.Document, region)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity, err.Error())
		return
	}
	created, err := h.deps.Surveys.CreateSurveyInRegion(r.Context(), region.ID, *req.StudyID, def, h.deps.Now())
	if err != nil {
		if errors.Is(err, surveys.ErrNotFound) {
			writeJSONError(w, h.deps.Logger, http.StatusNotFound, "study not found")
			return
		}
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "create survey", err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/api/admin/v1/regions/%d/surveys/%d", region.ID, created.ID))
	writeJSON(w, h.deps.Logger, http.StatusCreated, surveys.DocumentFromSurvey(created))
}

// getSurvey handles GET /api/admin/v1/regions/{regionId}/surveys/{id},
// writing the exact document PUT accepts back (design spec section 2.13).
func (h *adminSurveysHandler) getSurvey(w http.ResponseWriter, r *http.Request) {
	s, ok := loadSurvey(w, r, h.deps)
	if !ok {
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, surveys.DocumentFromSurvey(s))
}

// putSurvey handles PUT /api/admin/v1/regions/{regionId}/surveys/{id}. A
// present study_id is refused rather than obeyed: PUT edits a survey in
// place and must not move it to a different study (design spec section
// 2.13). Questions stay editable after responses exist (Postgres parity):
// each stored answer snapshots its question's label and type.
func (h *adminSurveysHandler) putSurvey(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	current, ok := loadSurvey(w, r, h.deps)
	if !ok {
		return
	}
	var req surveyWriteRequest
	if err := decodeJSONStrict(w, r, maxSurveyBody, &req); err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	if err := rejectServerOwned(req.Document); err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if req.StudyID != nil {
		writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity,
			"study_id cannot be changed; a survey cannot be moved between studies")
		return
	}
	def, err := definitionFromRequest(req.Document, region)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusUnprocessableEntity, err.Error())
		return
	}
	updated, err := h.deps.Surveys.UpdateSurvey(r.Context(), current.ID, def, h.deps.Now())
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "update survey", err)
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, surveys.DocumentFromSurvey(updated))
}

// deleteSurvey handles DELETE /api/admin/v1/regions/{regionId}/surveys/{id}.
// A survey with responses deletes too, taking them with it (Postgres
// parity).
func (h *adminSurveysHandler) deleteSurvey(w http.ResponseWriter, r *http.Request) {
	s, ok := loadSurvey(w, r, h.deps)
	if !ok {
		return
	}
	responses, err := h.deps.Surveys.CountResponses(r.Context(), s.ID)
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "count responses for survey delete", err)
		return
	}
	if err := h.deps.Surveys.DeleteSurvey(r.Context(), s.ID); err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "delete survey", err)
		return
	}
	auditDelete(r, h.deps.Logger, "admin: survey deleted",
		slog.Int64("region_id", s.Study.RegionID), slog.Int64("study_id", s.StudyID), slog.Int64("survey_id", s.ID),
		slog.Int64("responses_deleted", responses))
	w.WriteHeader(http.StatusNoContent)
}

// auditDelete logs one cascading delete of agency data with the caller who
// asked for it: responses are rider data, and after the cascade this line is
// the only record of what was removed. The principal renders through its
// LogValue, which carries no secret.
func auditDelete(r *http.Request, logger *slog.Logger, msg string, attrs ...slog.Attr) {
	args := []any{slog.Bool("audit", true)}
	if p, ok := principalFrom(r.Context()); ok {
		args = append(args, slog.Any("caller", p))
	}
	for _, a := range attrs {
		args = append(args, a)
	}
	logger.Info(msg, args...)
}

// writeSurveyStoreError maps a survey repository error onto a response. It
// is reached only after a handler's own loader (loadStudy / loadSurvey) has
// already fenced the request by region, so surveys.ErrNotFound arriving
// here is a race -- the row vanished between the load and the write --
// rather than the ordinary tenancy 404 those loaders already answer with a
// noun-specific body ("study not found" / "survey not found").
//
// ErrUnknownQuestion is reported with the sentinel's own .Error() text,
// never err.Error(): the repository wraps it in the failing SQL statement,
// which is exactly the internal detail design spec section 5 says a 4xx
// body must not carry.
func writeSurveyStoreError(ctx context.Context, w http.ResponseWriter, logger *slog.Logger, op string, err error) {
	var valErr *surveys.ValidationError
	switch {
	case errors.Is(err, surveys.ErrNotFound):
		writeJSONError(w, logger, http.StatusNotFound, "not found")
	case errors.Is(err, surveys.ErrUnknownQuestion):
		// The document named an id that is not this survey's: a body
		// fault, reported with the sentinel's own text (design spec
		// section 5).
		writeJSONError(w, logger, http.StatusUnprocessableEntity, surveys.ErrUnknownQuestion.Error())
	case errors.As(err, &valErr):
		writeJSONError(w, logger, http.StatusUnprocessableEntity, valErr.Error())
	case errors.Is(err, surveys.ErrInvalid):
		writeJSONError(w, logger, http.StatusUnprocessableEntity, surveys.ErrInvalid.Error())
	default:
		serverErrorJSON(ctx, w, logger, op, err)
	}
}
