package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

// adminResponsesHandler serves the survey response read endpoints (region
// API keys and admin API design spec section 5.2; CSV format is surveys
// design spec section 2.14): the two views onto one survey's responses
// (JSON list, CSV export) and the single-response lookup by public id.
type adminResponsesHandler struct {
	deps Deps
}

// listResponses handles
// GET /api/admin/v1/regions/{regionId}/surveys/{id}/responses. It pages by
// cursor (SC-21) or, with ?offset=, by offset; either way X-Total-Count
// carries the survey's response count.
//
// loadSurvey runs first and is what makes a foreign survey id a 404 rather
// than an empty array: the survey itself is the tenancy fence here, not a
// per-row filter.
func (h *adminResponsesHandler) listResponses(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("view") == "coverage" {
		h.responseCoverage(w, r)
		return
	}
	s, ok := loadSurvey(w, r, h.deps)
	if !ok {
		return
	}
	limit, err := pageLimit(r, h.deps.adminListCap())
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	offset, offsetSet, err := pageOffset(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	after, err := responseCursor(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	var list []surveys.Response
	var total int64
	if offsetSet {
		list, total, err = h.deps.Surveys.ListResponsesOffsetWithCount(r.Context(), s.ID, limit, offset)
	} else {
		list, total, err = h.deps.Surveys.ListResponsesPageWithCount(r.Context(), s.ID, after, limit+1)
	}
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "list survey responses", err)
		return
	}
	if !offsetSet {
		list = trimPage(w, list, limit, func(resp surveys.Response) string {
			return formatResponseCursor(surveys.CursorAfter(resp))
		})
	}
	setTotalCount(w, total)
	out := make([]surveys.ResponseDocument, 0, len(list))
	for _, resp := range list {
		out = append(out, surveys.DocumentFromResponse(resp))
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

const (
	responseCountDefaultDays = 30
	responseCountMaxDays     = 366
)

type responseCountBucket struct {
	Date      string `json:"date"`
	Responses int64  `json:"responses"`
}

type responseCountsJSON struct {
	Timezone string                `json:"timezone"`
	Buckets  []responseCountBucket `json:"buckets"`
}

func responseDate(raw, label string, fallback time.Time) (time.Time, error) {
	if raw == "" {
		return fallback, nil
	}
	day, err := time.Parse(time.DateOnly, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be a date in YYYY-MM-DD format", label)
	}
	return day, nil
}

func responseCountWindow(r *http.Request, now time.Time) (start, end time.Time, err error) {
	query := r.URL.Query()
	year, month, day := now.Date()
	today := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	end, err = responseDate(query.Get("end_date"), "end_date", today)
	if err != nil {
		return start, end, err
	}
	start, err = responseDate(query.Get("start_date"), "start_date", end.AddDate(0, 0, 1-responseCountDefaultDays))
	if err != nil {
		return start, end, err
	}
	if end.Before(start) {
		return start, end, errors.New("end_date must be on or after start_date")
	}
	if end.After(start.AddDate(0, 0, responseCountMaxDays-1)) {
		return start, end, fmt.Errorf("response count window may span at most %d days", responseCountMaxDays)
	}
	return start, end.AddDate(0, 0, 1), nil
}

// responseCounts handles GET .../surveys/{id}/response_counts.
func (h *adminResponsesHandler) responseCounts(w http.ResponseWriter, r *http.Request) {
	s, ok := loadSurvey(w, r, h.deps)
	if !ok {
		return
	}
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	loc, err := time.LoadLocation(region.Timezone)
	if err != nil {
		loc = time.UTC
	}
	start, end, err := responseCountWindow(r, h.deps.Now().In(loc))
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	var boundaries []time.Time
	var buckets []responseCountBucket
	// Advance calendar labels independently of the length of each local day.
	for date := start; !date.After(end); date = date.AddDate(0, 0, 1) {
		year, month, day := date.Date()
		boundaries = append(boundaries, time.Date(year, month, day, 0, 0, 0, 0, loc))
		if date.Before(end) {
			buckets = append(buckets, responseCountBucket{Date: date.Format(time.DateOnly)})
		}
	}
	daily, err := h.deps.Surveys.DailyResponseCounts(r.Context(), s.ID, boundaries)
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "count daily survey responses", err)
		return
	}
	for i, count := range daily {
		buckets[i].Responses = count
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, responseCountsJSON{Timezone: loc.String(), Buckets: buckets})
}

// responsesCSV handles
// GET /api/admin/v1/regions/{regionId}/surveys/{id}/responses.csv.
//
// The filename is fixed and server-generated (writeCSVHeaders) even though
// the survey has a name: a name is author-supplied text, and putting it in
// a Content-Disposition header is exactly the injection this route must
// not reopen.
func (h *adminResponsesHandler) responsesCSV(w http.ResponseWriter, r *http.Request) {
	s, ok := loadSurvey(w, r, h.deps)
	if !ok {
		return
	}
	// The first page is read before any header is written, so a store
	// failure up front is still a clean 500. All pages read inside one read
	// snapshot and stream bounded memory (SC-21).
	pageSize := h.deps.adminListCap()
	var headersSent bool
	err := h.deps.Surveys.ExportResponsesSnapshot(r.Context(), s.ID, func(nextPage func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error {
		first, pageErr := nextPage(surveys.ResponseCursor{}, pageSize)
		if pageErr != nil {
			return pageErr
		}
		writeCSVHeaders(w, fmt.Sprintf("survey-%d-responses.csv", s.ID))
		headersSent = true
		return surveys.StreamResponsesCSV(w, s, func(yield func([]surveys.Response) error) error {
			page := first
			for {
				if yieldErr := yield(page); yieldErr != nil {
					return yieldErr
				}
				if len(page) < pageSize {
					return nil
				}
				next, nextErr := nextPage(surveys.CursorAfter(page[len(page)-1]), pageSize)
				if nextErr != nil {
					return nextErr
				}
				page = next
			}
		})
	})
	if err != nil {
		if !headersSent {
			writeSurveyStoreError(r.Context(), w, h.deps.Logger, "list survey responses", err)
			return
		}
		h.deps.Logger.Warn("httpapi: write survey responses csv", "err", err)
	}
}

// getResponse handles
// GET /api/admin/v1/regions/{regionId}/survey_responses/{publicId}.
func (h *adminResponsesHandler) getResponse(w http.ResponseWriter, r *http.Request) {
	resp, ok := loadResponse(w, r, h.deps)
	if !ok {
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, surveys.DocumentFromResponse(resp))
}

type questionCoverageJSON struct {
	QuestionID int64 `json:"question_id"`
	Answered   int64 `json:"answered"`
	Unanswered int64 `json:"unanswered"`
}

type responseCoverageJSON struct {
	Responses int64                  `json:"responses"`
	Questions []questionCoverageJSON `json:"questions"`
}

// responseCoverage reports answer presence without retrieving answer values.
func (h *adminResponsesHandler) responseCoverage(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	id, err := pathInt64(r, "id")
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	coverage, err := h.deps.Surveys.ResponseCoverage(r.Context(), region.ID, id)
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "survey response coverage", err)
		return
	}
	out := responseCoverageJSON{
		Responses: coverage.Responses, Questions: make([]questionCoverageJSON, 0, len(coverage.Questions)),
	}
	for _, q := range coverage.Questions {
		out.Questions = append(out.Questions, questionCoverageJSON{
			QuestionID: q.QuestionID, Answered: q.Answered, Unanswered: coverage.Responses - q.Answered,
		})
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}
