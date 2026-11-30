package httpapi

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/OneBusAway/sidecar/internal/securetoken"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

// surveyWritesPerMinute is the shared create+amend bucket (surveys design
// spec §2.9). The apps send one create and at most one amend per survey.
const surveyWritesPerMinute = 60

// maxIdentifierLen caps user_identifier and stop_identifier (surveys design
// spec §2.5, §2.7), matching the push registration description cap.
const maxIdentifierLen = 255

// Per-rider caps on survey response creates (SC-09), per survey and
// user_identifier. The apps create one response (the hero question) and
// amend it with the rest, and amends are never counted; the headroom on a
// single-response survey covers a create retried after its 201 was lost.
const (
	// MaxResponsesPerRider caps creates on a single-response survey.
	MaxResponsesPerRider = 3
	// MaxResponsesPerRiderMultiple caps creates on a survey that allows
	// multiple responses.
	MaxResponsesPerRiderMultiple = 50
)

type surveysHandler struct{ deps Deps }

// writeErrors writes the spec §2.5 {"errors": [...]} shape the survey
// endpoints use -- distinct from errorWithMessages' {"error","messages"}.
func writeErrors(w http.ResponseWriter, logger *slog.Logger, msgs []string) {
	writeJSON(w, logger, http.StatusUnprocessableEntity, map[string]any{"errors": msgs})
}

// Wire shapes. Every key is always present: iOS hard-requires most of them
// and Android reads a null boolean as false (surveys design spec §2.3).
type studyJSON struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type questionJSON struct {
	ID       int64           `json:"id"`
	Position int64           `json:"position"`
	Required bool            `json:"required"`
	Content  surveys.Content `json:"content"`
}

type surveyJSON struct {
	ID                      int64          `json:"id"`
	Name                    string         `json:"name"`
	StartDate               *string        `json:"start_date"`
	EndDate                 *string        `json:"end_date"`
	CreatedAt               string         `json:"created_at"`
	UpdatedAt               string         `json:"updated_at"`
	ShowOnMap               bool           `json:"show_on_map"`
	ShowOnStops             bool           `json:"show_on_stops"`
	AlwaysVisible           bool           `json:"always_visible"`
	AllowsMultipleResponses bool           `json:"allows_multiple_responses"`
	RequireStopIDInResponse bool           `json:"require_stop_id_in_response"`
	VisibleStopList         []string       `json:"visible_stop_list"`
	VisibleRouteList        []string       `json:"visible_route_list"`
	Study                   studyJSON      `json:"study"`
	Questions               []questionJSON `json:"questions"`
}

func surveyToJSON(s surveys.Survey) surveyJSON {
	out := surveyJSON{
		ID: s.ID, Name: s.Name,
		CreatedAt: surveys.FormatTime(s.CreatedAt), UpdatedAt: surveys.FormatTime(s.UpdatedAt),
		ShowOnMap: s.ShowOnMap, ShowOnStops: s.ShowOnStops, AlwaysVisible: s.AlwaysVisible,
		AllowsMultipleResponses: s.AllowsMultipleResponses,
		RequireStopIDInResponse: s.RequireStopIDInResponse,
		VisibleStopList:         s.VisibleStopList, VisibleRouteList: s.VisibleRouteList, // nil -> null
		Study:     studyJSON{ID: s.Study.ID, Name: s.Study.Name, Description: s.Study.Description},
		Questions: make([]questionJSON, 0, len(s.Questions)),
	}
	if s.StartTime != nil {
		v := surveys.FormatTime(*s.StartTime)
		out.StartDate = &v
	}
	if s.EndTime != nil {
		v := surveys.FormatTime(*s.EndTime)
		out.EndDate = &v
	}
	for _, q := range s.Questions {
		out.Questions = append(out.Questions, questionJSON{ID: q.ID, Position: q.Position, Required: q.Required, Content: q.Content})
	}
	return out
}

// list serves GET /api/v1/regions/{regionId}/surveys[.json] (spec §7.1).
// user_id is required and otherwise unused, as in the reference; the apps
// track completion locally.
func (h *surveysHandler) list(w http.ResponseWriter, r *http.Request) {
	region, ok := resolveRegion(w, r, h.deps)
	if !ok {
		return
	}
	if strings.TrimSpace(r.URL.Query().Get("user_id")) == "" {
		writeErrors(w, h.deps.Logger, []string{"user_id is required"})
		return
	}
	list, err := h.deps.Surveys.ListActiveSurveys(r.Context(), region.ID, h.deps.Now())
	if err != nil {
		writeServerError(w, h.deps.Logger, region.ID, "list surveys", err)
		return
	}
	out := make([]surveyJSON, 0, len(list))
	for _, s := range list {
		out = append(out, surveyToJSON(s))
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, map[string]any{
		"surveys": out,
		"region":  map[string]any{"id": region.ID, "name": region.Name},
	})
}

const (
	surveyNotFoundBody   = "Couldn't find Survey"
	responseNotFoundBody = "Couldn't find SurveyResponse"
)

// parseSurveyParams applies the §4.3 step-1 body rules: the size error is
// the one parser message fit for the wire; anything else (which embeds
// encoding/json internals) is logged and replaced with a fixed message.
func (h *surveysHandler) parseSurveyParams(w http.ResponseWriter, r *http.Request, op string) (params, bool) {
	p, err := parseRequestParams(w, r, requestBodyLimit)
	if err == nil {
		return p, true
	}
	msg := "request body is invalid"
	if errors.Is(err, errBodyTooLarge) {
		msg = err.Error()
	}
	h.deps.Logger.Info("httpapi: rejected "+op, "reason", "unparseable body", "err", err)
	writeErrors(w, h.deps.Logger, []string{msg})
	return params{}, false
}

// coordinate parses an optional stop coordinate: (value, present, valid).
// Present means the key arrived with a non-blank value of any JSON type; a
// value str cannot coerce (an array or object) is present and invalid, not
// absent, so "blank" stays reserved for a missing coordinate (surveys
// design spec §2.7).
func coordinate(p params, key string, limit float64) (v *float64, present, valid bool) {
	if _, exists := p.m[key]; !exists {
		return nil, false, true
	}
	s, ok := p.str(key)
	if ok && s == "" {
		return nil, false, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if !ok || err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, true, false
	}
	if math.Abs(f) > limit {
		return &f, true, false
	}
	return &f, true, true
}

func responseBody(resp surveys.Response) map[string]any {
	return map[string]any{"survey_response": map[string]any{
		"id":              resp.PublicID,
		"user_identifier": resp.UserIdentifier,
		"update_path":     "/api/v1/survey_responses/" + resp.PublicID,
	}}
}

// create serves POST /api/v1/survey_responses[/] (spec §7.2). Validation
// collects every applicable message in the spec's order, including the
// responses parse, so a request with two problems reports both (surveys
// design spec §2.7).
func (h *surveysHandler) create(w http.ResponseWriter, r *http.Request) {
	p, ok := h.parseSurveyParams(w, r, "survey response")
	if !ok {
		return
	}
	surveyID, ok := p.int64("survey_id")
	if !ok {
		writeJSONError(w, h.deps.Logger, http.StatusNotFound, surveyNotFoundBody)
		return
	}
	survey, err := h.deps.Surveys.GetSurvey(r.Context(), surveyID)
	if err != nil {
		if errors.Is(err, surveys.ErrNotFound) {
			writeJSONError(w, h.deps.Logger, http.StatusNotFound, surveyNotFoundBody)
			return
		}
		writeServerError(w, h.deps.Logger, 0, fmt.Sprintf("get survey %d for response", surveyID), err)
		return
	}
	if !survey.ActiveAt(h.deps.Now()) {
		// A survey the rider-facing list would not show (SC-09) is the same
		// 404 as an unknown id: ids are sequential, so anything else would
		// let a caller file responses against drafts and closed surveys.
		writeJSONError(w, h.deps.Logger, http.StatusNotFound, surveyNotFoundBody)
		return
	}

	in, msgs := validateResponseParams(p)
	if survey.RequireStopIDInResponse && strings.TrimSpace(in.StopIdentifier) == "" {
		// OBACloud's SurveyResponse validated stop_identifier presence on a
		// survey that requires it; same message, same 422 shape.
		msgs = append(msgs, "Stop identifier can't be blank")
	}
	if len(msgs) > 0 {
		h.deps.Logger.Info("httpapi: rejected survey response", "survey_id", survey.ID, "messages", len(msgs))
		writeErrors(w, h.deps.Logger, msgs)
		return
	}
	limit := int64(MaxResponsesPerRider)
	if survey.AllowsMultipleResponses {
		limit = MaxResponsesPerRiderMultiple
	}
	if n, countErr := h.deps.Surveys.CountResponsesByUser(r.Context(), survey.ID, in.UserIdentifier); countErr != nil {
		writeServerError(w, h.deps.Logger, 0, "count rider responses", fmt.Errorf("survey %d: %w", survey.ID, countErr))
		return
	} else if n >= limit {
		h.deps.Logger.Info("httpapi: rejected survey response", "survey_id", survey.ID, "reason", "per-rider cap")
		writeErrors(w, h.deps.Logger, []string{"User identifier has already responded to this survey"})
		return
	}

	in.SurveyID = survey.ID
	if in.PublicID, err = securetoken.New(); err != nil {
		writeServerError(w, h.deps.Logger, 0, "mint survey response id", err)
		return
	}
	// The per-rider cap is enforced atomically inside the write transaction
	// (CappedCreator.CreateResponseCapped), not only by the
	// CountResponsesByUser pre-check above: concurrent creates from the same
	// user can't race past it. Repositories that can't enforce it fall
	// back to CreateResponse.
	var resp surveys.Response
	if capper, ok := h.deps.Surveys.(surveys.CappedCreator); ok {
		resp, err = capper.CreateResponseCapped(r.Context(), in, h.deps.Now(), limit)
	} else {
		resp, err = h.deps.Surveys.CreateResponse(r.Context(), in, h.deps.Now())
	}
	if err != nil {
		if errors.Is(err, surveys.ErrNotFound) {
			writeJSONError(w, h.deps.Logger, http.StatusNotFound, surveyNotFoundBody)
			return
		}
		if errors.Is(err, surveys.ErrTooManyResponses) {
			// The atomic check lost a race with a concurrent create; same
			// 422 shape and message as the pre-check.
			h.deps.Logger.Info("httpapi: rejected survey response", "survey_id", survey.ID, "reason", "per-rider cap")
			writeErrors(w, h.deps.Logger, []string{"User identifier has already responded to this survey"})
			return
		}
		// The sqlite adapter's error strings never embed rider data
		// (internal/store/sqlite/surveys.go), so the real cause is safe
		// to log and worth keeping for diagnosability (surveys design
		// spec §4.5).
		writeServerError(w, h.deps.Logger, 0, "create survey response", fmt.Errorf("survey %d: %w", survey.ID, err))
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusCreated, responseBody(resp))
}

// validateResponseParams reads the rider-supplied fields of a new response
// and collects every validation message in the spec's order. SurveyID and
// PublicID are left for the caller.
func validateResponseParams(p params) (in surveys.NewResponse, msgs []string) {
	in.UserIdentifier, _ = p.str("user_identifier")
	switch {
	case in.UserIdentifier == "":
		msgs = append(msgs, "User identifier can't be blank")
	case len(in.UserIdentifier) > maxIdentifierLen:
		msgs = append(msgs, fmt.Sprintf("User identifier is too long (maximum is %d characters)", maxIdentifierLen))
	}
	in.StopIdentifier, _ = p.str("stop_identifier")
	if len(in.StopIdentifier) > maxIdentifierLen {
		msgs = append(msgs, fmt.Sprintf("Stop identifier is too long (maximum is %d characters)", maxIdentifierLen))
	}
	var latPresent, latValid, lonPresent, lonValid bool
	in.StopLatitude, latPresent, latValid = coordinate(p, "stop_latitude", 90)
	in.StopLongitude, lonPresent, lonValid = coordinate(p, "stop_longitude", 180)
	// Android sends 0.0/0.0 with no identifier on every submission; only an
	// identifier without coordinates is an error (surveys design spec §2.7).
	// A present-but-unparseable coordinate is always "invalid", whether or
	// not stop_identifier is present -- "blank" is reserved for absent.
	if in.StopIdentifier != "" && !latPresent {
		msgs = append(msgs, "Stop latitude can't be blank")
	}
	if in.StopIdentifier != "" && !lonPresent {
		msgs = append(msgs, "Stop longitude can't be blank")
	}
	if latPresent && !latValid {
		msgs = append(msgs, "Stop latitude is invalid")
	}
	if lonPresent && !lonValid {
		msgs = append(msgs, "Stop longitude is invalid")
	}
	raw, hasRaw := p.rawString("responses")
	if !hasRaw {
		msgs = append(msgs, surveys.ErrMalformedAnswers.Error())
		return in, msgs
	}
	var err error
	if in.Answers, err = surveys.ParseAnswers(raw); err != nil {
		msgs = append(msgs, err.Error())
	}
	return in, msgs
}

// amend serves POST|PUT|PATCH /api/v1/survey_responses/{responseId}: the
// same merge for all three verbs (iOS PUTs, Android POSTs, the OpenAPI says
// PATCH). Every parameter but responses is ignored.
func (h *surveysHandler) amend(w http.ResponseWriter, r *http.Request) {
	publicID := r.PathValue("responseId")
	p, ok := h.parseSurveyParams(w, r, "survey response amend")
	if !ok {
		return
	}
	raw, hasRaw := p.rawString("responses")
	if !hasRaw {
		writeErrors(w, h.deps.Logger, []string{surveys.ErrMalformedAnswers.Error()})
		return
	}
	answers, err := surveys.ParseAnswers(raw)
	if err != nil {
		h.deps.Logger.Info("httpapi: rejected survey response amend", "messages", 1)
		writeErrors(w, h.deps.Logger, []string{err.Error()})
		return
	}
	resp, err := h.deps.Surveys.AmendResponse(r.Context(), publicID, answers, h.deps.Now())
	if err != nil {
		switch {
		case errors.Is(err, surveys.ErrNotFound):
			writeJSONError(w, h.deps.Logger, http.StatusNotFound, responseNotFoundBody)
		case errors.Is(err, surveys.ErrTooManyAnswers):
			h.deps.Logger.Info("httpapi: rejected survey response amend", "reason", "answer cap", "err", err)
			writeErrors(w, h.deps.Logger, []string{surveys.ErrTooManyAnswers.Error()})
		default:
			// Same rationale as create: the adapter's error text is safe
			// to log verbatim.
			writeServerError(w, h.deps.Logger, 0, "amend survey response", fmt.Errorf("response %s: %w", publicID, err))
		}
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, responseBody(resp))
}
