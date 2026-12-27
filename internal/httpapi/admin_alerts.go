package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// maxAdminBody caps admin JSON request bodies at 64 KB. Alert text is prose,
// not payloads; anything larger is either a mistake or an attempt to make the
// server buffer for free.
const maxAdminBody = 64 * 1024

// alertJSON is the response shape for a single alert (design spec §5).
//
// Translations are grouped per language here even though storage is per
// field: an author edits "the Spanish version" of an alert, not "the Spanish
// header row" and "the Spanish description row".
//
// Translations are populated by the single-alert endpoints, and by the list
// endpoint only when it is asked for them with ?include=translations (one
// bulk read, never a query per alert); otherwise the list leaves the array
// empty, as it always has.
type alertJSON struct {
	ID           int64             `json:"id"`
	RegionID     int64             `json:"region_id"`
	AgencyID     string            `json:"agency_id"`
	Header       string            `json:"header"`
	Description  string            `json:"description"`
	URL          string            `json:"url"`
	Cause        string            `json:"cause"`
	Effect       string            `json:"effect"`
	Severity     string            `json:"severity"`
	StartTime    string            `json:"start_time"`
	EndTime      *string           `json:"end_time"`
	Published    bool              `json:"published"`
	IsTest       bool              `json:"is_test"`
	CreatedAt    string            `json:"created_at"`
	UpdatedAt    string            `json:"updated_at"`
	Translations []translationJSON `json:"translations"`
	FeedPreview  json.RawMessage   `json:"feed_preview,omitempty"`
}

// translationJSON is one language's rendering of an alert. A nil Header or
// Description means that field has no translation, which is different from a
// translation whose text is empty. Stale is true when any translated field
// no longer matches the English it was made from -- the feed withholds it,
// and a review UI should say so (migration design spec §2.4).
//
// Status ("machine" | "edited") and TranslatedAt are the language's
// provenance, taken from its most recently translated field; both are null
// for a translation written before provenance was recorded (unknown).
type translationJSON struct {
	Language     string  `json:"language"`
	Header       *string `json:"header"`
	Description  *string `json:"description"`
	Stale        bool    `json:"stale"`
	Status       *string `json:"status"`
	TranslatedAt *string `json:"translated_at"`
}

// createAlertRequest is the POST /regions/{regionId}/alerts body.
type createAlertRequest struct {
	// RegionID survives only so that a stale client sending it is refused
	// rather than silently retargeted: the region is the path now. It stays a
	// pointer because region 0 is a real region (Tampa Bay), so "absent" and
	// "0" have to stay distinguishable for the refusal to be accurate.
	RegionID    *int64  `json:"region_id"`
	AgencyID    string  `json:"agency_id"`
	Header      string  `json:"header"`
	Description string  `json:"description"`
	URL         string  `json:"url"`
	Cause       string  `json:"cause"`
	Effect      string  `json:"effect"`
	Severity    string  `json:"severity"`
	StartTime   string  `json:"start_time"`
	EndTime     *string `json:"end_time"`
	IsTest      bool    `json:"is_test"`
}

// patchAlertRequest is the PATCH /alerts/{id} body. Every field is a pointer
// so that "absent" and "set to the zero value" stay distinguishable, which is
// what makes this a patch rather than a replace.
type patchAlertRequest struct {
	AgencyID    *string `json:"agency_id"`
	Header      *string `json:"header"`
	Description *string `json:"description"`
	URL         *string `json:"url"`
	Cause       *string `json:"cause"`
	Effect      *string `json:"effect"`
	Severity    *string `json:"severity"`
	StartTime   *string `json:"start_time"`
	EndTime     *string `json:"end_time"`
	// ClearEndTime reverts to the feed's default fallback duration. JSON
	// cannot distinguish an explicit null from an absent field, so clearing
	// needs a flag of its own; it is the CLI's --no-end.
	ClearEndTime bool  `json:"clear_end_time"`
	IsTest       *bool `json:"is_test"`
}

// translationRequest is the PUT /alerts/{id}/translations/{lang} body. Both
// text fields are pointers: an absent field leaves that field's translation
// alone, while a blank one is rejected. Status and TranslatedAt are the
// provenance stored with every field written: status defaults to "edited"
// and translated_at (RFC 3339 with an explicit offset) to now.
type translationRequest struct {
	Header       *string `json:"header"`
	Description  *string `json:"description"`
	Status       *string `json:"status"`
	TranslatedAt *string `json:"translated_at"`
}

// adminAlertsHandler serves the authenticated alert-authoring endpoints. It is
// separate from alertsHandler, which serves the unauthenticated rider feed.
type adminAlertsHandler struct {
	deps Deps
}

// list handles GET /api/admin/v1/regions/{regionId}/alerts.
//
// The region is the collection's scope, not a filter: there is no way to ask
// for every region's alerts at once. Search and filters apply only to the
// region in the path.
func (h *adminAlertsHandler) list(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}

	withTranslations, err := includeTranslations(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	filter, err := parseAlertListFilter(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	list, err := h.deps.Alerts.List(r.Context(), alerts.ListFilter{RegionID: &region.ID, WithTranslations: withTranslations})
	if err != nil {
		h.storeError(r.Context(), w, "list alerts", err)
		return
	}

	// Built with make so an empty result marshals as [] rather than null; a
	// nil slice would make every caller special-case the empty case.
	out := make([]alertJSON, 0, len(list))
	for _, a := range list {
		if filter.matches(a) {
			out = append(out, toAlertJSON(a))
		}
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

type alertListFilter struct {
	query     string
	published *bool
	test      *bool
}

func parseAlertListFilter(r *http.Request) (alertListFilter, error) {
	q := r.URL.Query()
	f := alertListFilter{query: strings.ToLower(strings.TrimSpace(q.Get("q")))}
	switch status := q.Get("status"); status {
	case "":
	case "draft", "published":
		published := status == "published"
		f.published = &published
	default:
		return f, errors.New("status must be draft or published")
	}
	switch test := q.Get("test"); test {
	case "":
	case "true", "false":
		isTest := test == "true"
		f.test = &isTest
	default:
		return f, errors.New("test must be true or false")
	}
	return f, nil
}

func (f alertListFilter) matches(a alerts.Alert) bool {
	if f.published != nil && a.Published != *f.published || f.test != nil && a.IsTest != *f.test {
		return false
	}
	return f.query == "" || strings.Contains(strings.ToLower(a.HeaderText), f.query) ||
		strings.Contains(strings.ToLower(a.DescriptionText), f.query)
}

// includeTranslations reads the list's ?include= (a comma-separated set
// whose one member is "translations"). An unknown member is a 400 rather
// than ignored, so a typo cannot silently degrade to the bare list.
func includeTranslations(r *http.Request) (bool, error) {
	raw := r.URL.Query().Get("include")
	if raw == "" {
		return false, nil
	}
	with := false
	for part := range strings.SplitSeq(raw, ",") {
		switch strings.TrimSpace(part) {
		case "translations":
			with = true
		default:
			return false, fmt.Errorf("unknown include %q; the only include is translations", strings.TrimSpace(part))
		}
	}
	return with, nil
}

// get handles GET /api/admin/v1/regions/{regionId}/alerts/{id}.
func (h *adminAlertsHandler) get(w http.ResponseWriter, r *http.Request) {
	a, ok := loadAlert(w, r, h.deps)
	if !ok {
		return
	}
	out := toAlertJSON(a)
	if r.URL.Query().Get("include") == "feed_preview" {
		w.Header().Set("Cache-Control", "no-store")
		preview := alerts.BuildFeed([]alerts.Alert{a}, alerts.FeedOptions{Now: h.deps.Now()})
		body, err := protojson.Marshal(preview)
		if err != nil {
			serverErrorJSON(r.Context(), w, h.deps.Logger, "render alert feed preview", err)
			return
		}
		out.FeedPreview = body
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

// create handles POST /api/admin/v1/regions/{regionId}/alerts.
//
// Everything that can be checked is checked before the write -- timestamps,
// window, resolved agency id, enums -- so a rejected create never leaves a
// partial row behind and the client gets a message naming the actual problem.
// The repository re-validates as a backstop; see storeError for why a backstop
// failure is a 500 rather than a 400.
func (h *adminAlertsHandler) create(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	var req createAlertRequest
	if err := decodeJSON(w, r, maxAdminBody, &req); err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	if req.RegionID != nil {
		// Rejected, not ignored: a stale client that still sends region_id
		// must not believe it targeted a region (design spec section 5.1).
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
			"region_id is not accepted; the region comes from the path")
		return
	}
	if strings.TrimSpace(req.Header) == "" {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, "header is required")
		return
	}
	if req.Description != "" && strings.TrimSpace(req.Description) == "" {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
			`description must not be whitespace only; send "" for no description`)
		return
	}
	if urlErr := alerts.ValidateURL(req.URL); urlErr != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, urlErr.Error())
		return
	}

	ctx := r.Context()
	startTime, err := parseInstantJSON(req.StartTime, region)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	var endTime *time.Time
	if req.EndTime != nil {
		end, endErr := parseInstantJSON(*req.EndTime, region)
		if endErr != nil {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest, endErr.Error())
			return
		}
		endTime = &end
	}
	if winErr := alerts.ValidateWindow(startTime, endTime, h.deps.Now()); winErr != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, winErr.Error())
		return
	}

	// agency_id resolves at author time exactly as the CLI's `alert create`
	// does: the resolved value is what gets stored, so a published alert never
	// changes agency underneath a later directory sync or region edit.
	agencyID := req.AgencyID
	if strings.TrimSpace(agencyID) == "" {
		agencyID = region.DefaultAgencyID
	}
	if strings.TrimSpace(agencyID) == "" {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, fmt.Sprintf(
			"no agency_id given and region %d has no default agency id; "+
				"set one with PATCH /api/admin/v1/regions/%d or pass agency_id",
			region.ID, region.ID))
		return
	}

	cause, err := alerts.ParseCause(req.Cause)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	effect, err := alerts.ParseEffect(req.Effect)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	severity, err := alerts.ParseSeverity(req.Severity)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}

	created, err := h.deps.Alerts.Create(ctx, alerts.NewAlert{
		RegionID:        region.ID,
		AgencyID:        agencyID,
		HeaderText:      req.Header,
		DescriptionText: req.Description,
		URL:             req.URL,
		Cause:           cause,
		Effect:          effect,
		Severity:        severity,
		StartTime:       startTime,
		EndTime:         endTime,
		IsTest:          req.IsTest,
	}, h.deps.Now())
	if err != nil {
		h.storeError(r.Context(), w, "create alert", err)
		return
	}

	w.Header().Set("Location", fmt.Sprintf("/api/admin/v1/regions/%d/alerts/%d", region.ID, created.ID))
	writeJSON(w, h.deps.Logger, http.StatusCreated, toAlertJSON(created))
}

func (h *adminAlertsHandler) copyAsDraft(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	id, err := pathInt64(r, "id")
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	draft, err := h.deps.Alerts.CopyAsDraft(r.Context(), region.ID, id, h.deps.Now())
	if err != nil {
		h.storeError(r.Context(), w, "copy alert as draft", err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/api/admin/v1/regions/%d/alerts/%d", region.ID, draft.ID))
	writeJSON(w, h.deps.Logger, http.StatusCreated, toAlertJSON(draft))
}

// patch handles PATCH /api/admin/v1/regions/{regionId}/alerts/{id}, mapping
// the request 1:1 onto alerts.Patch.
//
// The window is validated against the *merged* view -- the stored row with the
// patch applied -- so editing only the end time is still checked against the
// alert's existing start, and vice versa.
func (h *adminAlertsHandler) patch(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	current, ok := loadAlert(w, r, h.deps)
	if !ok {
		return
	}
	var req patchAlertRequest
	if decodeErr := decodeJSON(w, r, maxAdminBody, &req); decodeErr != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, decodeErr.Error())
		return
	}
	if req.EndTime != nil && req.ClearEndTime {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
			"send only one of end_time and clear_end_time")
		return
	}

	ctx := r.Context()
	patch := alerts.Patch{
		DescriptionText: req.Description,
		URL:             req.URL,
		ClearEndTime:    req.ClearEndTime,
		IsTest:          req.IsTest,
	}

	if req.Header != nil {
		// The column is NOT NULL but not non-empty: an empty header stores
		// fine and then ships a header-less alert to every rider reading the
		// feed. Same reasoning as the agency_id check just below.
		if strings.TrimSpace(*req.Header) == "" {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest, "header must not be empty")
			return
		}
		patch.HeaderText = req.Header
	}

	if req.AgencyID != nil {
		// The column is NOT NULL but not non-empty: an empty agency id stores
		// fine and then produces an informed_entity no OBA app matches.
		if strings.TrimSpace(*req.AgencyID) == "" {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest, "agency_id must not be empty")
			return
		}
		patch.AgencyID = req.AgencyID
	}

	if req.Description != nil && *req.Description != "" && strings.TrimSpace(*req.Description) == "" {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
			`description must not be whitespace only; send "" to clear it`)
		return
	}
	if req.URL != nil {
		if urlErr := alerts.ValidateURL(*req.URL); urlErr != nil {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest, urlErr.Error())
			return
		}
	}

	if req.StartTime != nil || req.EndTime != nil {
		// The context region, not a fresh lookup: loadAlert has already
		// established that the alert is in it, and the region is only needed
		// so a naive-datetime rejection can name the zone.
		if req.StartTime != nil {
			start, startErr := parseInstantJSON(*req.StartTime, region)
			if startErr != nil {
				writeJSONError(w, h.deps.Logger, http.StatusBadRequest, startErr.Error())
				return
			}
			patch.StartTime = &start
		}
		if req.EndTime != nil {
			end, endErr := parseInstantJSON(*req.EndTime, region)
			if endErr != nil {
				writeJSONError(w, h.deps.Logger, http.StatusBadRequest, endErr.Error())
				return
			}
			patch.EndTime = &end
		}
	}

	for _, e := range []struct {
		in    *string
		out   **string
		parse func(string) (string, error)
	}{
		{req.Cause, &patch.Cause, alerts.ParseCause},
		{req.Effect, &patch.Effect, alerts.ParseEffect},
		{req.Severity, &patch.Severity, alerts.ParseSeverity},
	} {
		if e.in == nil {
			continue
		}
		name, parseErr := e.parse(*e.in)
		if parseErr != nil {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest, parseErr.Error())
			return
		}
		*e.out = &name
	}

	effectiveStart := current.StartTime
	if patch.StartTime != nil {
		effectiveStart = *patch.StartTime
	}
	effectiveEnd := current.EndTime
	switch {
	case patch.ClearEndTime:
		effectiveEnd = nil
	case patch.EndTime != nil:
		effectiveEnd = patch.EndTime
	}
	if winErr := alerts.ValidateWindow(effectiveStart, effectiveEnd, h.deps.Now()); winErr != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, winErr.Error())
		return
	}

	if _, updateErr := h.deps.Alerts.Update(ctx, current.ID, patch, h.deps.Now()); updateErr != nil {
		h.storeError(r.Context(), w, "update alert", updateErr)
		return
	}
	h.respondWithAlert(w, r, current.ID, "get updated alert")
}

// delete handles DELETE /api/admin/v1/regions/{regionId}/alerts/{id}.
func (h *adminAlertsHandler) delete(w http.ResponseWriter, r *http.Request) {
	a, ok := loadAlert(w, r, h.deps)
	if !ok {
		return
	}
	if err := h.deps.Alerts.Delete(r.Context(), a.ID); err != nil {
		h.storeError(r.Context(), w, "delete alert", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setPublished builds the handler for POST /alerts/{id}/publish and its
// unpublish twin.
func (h *adminAlertsHandler) setPublished(published bool) http.HandlerFunc {
	op := "publish alert"
	if !published {
		op = "unpublish alert"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := loadAlert(w, r, h.deps)
		if !ok {
			return
		}
		if err := h.deps.Alerts.SetPublished(r.Context(), a.ID, published, h.deps.Now()); err != nil {
			h.storeError(r.Context(), w, op, err)
			return
		}
		h.respondWithAlert(w, r, a.ID, op)
	}
}

// putTranslation handles
// PUT /api/admin/v1/regions/{regionId}/alerts/{id}/translations/{lang}.
//
// Each provided field is stored with the SHA-256 of the alert's *current*
// English text for that field. Editing the English afterwards changes its
// hash, which marks the translation stale and makes the feed withhold it --
// riders read accurate English rather than outdated translated text.
func (h *adminAlertsHandler) putTranslation(w http.ResponseWriter, r *http.Request) {
	current, ok := loadAlert(w, r, h.deps)
	if !ok {
		return
	}
	language, err := pathLanguage(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}

	var req translationRequest
	if decodeErr := decodeJSON(w, r, maxAdminBody, &req); decodeErr != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, decodeErr.Error())
		return
	}
	if req.Header == nil && req.Description == nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, "provide header and/or description")
		return
	}
	// Checked before any write, so a blank field leaves the other one unsaved.
	if req.Header != nil && strings.TrimSpace(*req.Header) == "" {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, "header must not be empty")
		return
	}
	if req.Description != nil && strings.TrimSpace(*req.Description) == "" {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, "description must not be empty")
		return
	}
	status, translatedAt, err := translationProvenance(req, h.deps.Now())
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}

	ctx := r.Context()
	var fields []alerts.Translation
	for _, t := range []struct {
		text   *string
		field  alerts.Field
		source string
	}{
		{req.Header, alerts.FieldHeader, current.HeaderText},
		{req.Description, alerts.FieldDescription, current.DescriptionText},
	} {
		if t.text == nil {
			continue
		}
		fields = append(fields, alerts.Translation{
			Language:     language,
			Field:        t.field,
			Text:         *t.text,
			SourceSHA256: alerts.SourceHash(t.source),
			Status:       status,
			TranslatedAt: &translatedAt,
		})
	}
	if err := h.deps.Alerts.UpsertTranslations(ctx, current.ID, fields, h.deps.Now()); err != nil {
		h.storeError(ctx, w, "upsert translation", err)
		return
	}

	h.respondWithAlert(w, r, current.ID, "get translated alert")
}

// translationProvenance resolves a PUT's status and translated_at, applying
// the defaults (edited, now). Checked before any write, like the text.
func translationProvenance(req translationRequest, now time.Time) (string, time.Time, error) {
	status := alerts.TranslationEdited
	if req.Status != nil {
		switch *req.Status {
		case alerts.TranslationMachine, alerts.TranslationEdited:
			status = *req.Status
		default:
			return "", time.Time{}, fmt.Errorf("status must be %q or %q", alerts.TranslationMachine, alerts.TranslationEdited)
		}
	}
	at := now.UTC()
	if req.TranslatedAt != nil {
		parsed, err := time.Parse(time.RFC3339, *req.TranslatedAt)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("translated_at %q must be RFC 3339 with an explicit offset", *req.TranslatedAt)
		}
		at = parsed.UTC()
	}
	return status, at, nil
}

// deleteTranslation handles
// DELETE /api/admin/v1/regions/{regionId}/alerts/{id}/translations/{lang},
// removing every field row for that language.
func (h *adminAlertsHandler) deleteTranslation(w http.ResponseWriter, r *http.Request) {
	a, ok := loadAlert(w, r, h.deps)
	if !ok {
		return
	}
	language, err := pathLanguage(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	if delErr := h.deps.Alerts.DeleteTranslation(r.Context(), a.ID, language); delErr != nil {
		h.storeError(r.Context(), w, "delete translation", delErr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// respondWithAlert re-reads an alert and writes it as the 200 body. Update and
// SetPublished do not return translations, so every mutation that answers with
// the whole alert reads it back rather than reporting a translation-less
// version the SPA would render as "all translations gone".
func (h *adminAlertsHandler) respondWithAlert(w http.ResponseWriter, r *http.Request, id int64, op string) {
	a, err := h.deps.Alerts.Get(r.Context(), id)
	if err != nil {
		h.storeError(r.Context(), w, op, err)
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, toAlertJSON(a))
}

// storeError maps a repository error onto a response.
//
// Handlers pre-validate everything they can before calling the repository, so
// a validation error arriving here is a bug in this package, not a client
// mistake: reporting it as a 400 would tell the operator their request was
// wrong and hide the defect. Only the not-found sentinels are 4xx; everything
// else is a logged 500 with a fixed body.
func (h *adminAlertsHandler) storeError(ctx context.Context, w http.ResponseWriter, op string, err error) {
	writeStoreError(ctx, w, h.deps.Logger, op, err)
}

// writeStoreError is storeError's implementation, shared with the regions
// handler.
func writeStoreError(ctx context.Context, w http.ResponseWriter, logger *slog.Logger, op string, err error) {
	var valErr *alerts.ValidationError
	switch {
	case errors.Is(err, alerts.ErrNotFound):
		writeJSONError(w, logger, http.StatusNotFound, "alert not found")
	case errors.Is(err, regions.ErrNotFound):
		writeJSONError(w, logger, http.StatusNotFound, "region not found")
	case errors.As(err, &valErr):
		writeJSONError(w, logger, http.StatusBadRequest, valErr.Error())
	case errors.Is(err, alerts.ErrInvalid):
		writeJSONError(w, logger, http.StatusBadRequest, alerts.ErrInvalid.Error())
	default:
		serverErrorJSON(ctx, w, logger, op, err)
	}
}

// toAlertJSON renders a stored alert for the API: timestamps as RFC 3339 UTC,
// translations regrouped from per-field rows into one entry per language.
func toAlertJSON(a alerts.Alert) alertJSON {
	out := alertJSON{
		ID:           a.ID,
		RegionID:     a.RegionID,
		AgencyID:     a.AgencyID,
		Header:       a.HeaderText,
		Description:  a.DescriptionText,
		URL:          a.URL,
		Cause:        a.Cause,
		Effect:       a.Effect,
		Severity:     a.Severity,
		StartTime:    formatInstant(a.StartTime),
		Published:    a.Published,
		IsTest:       a.IsTest,
		CreatedAt:    formatInstant(a.CreatedAt),
		UpdatedAt:    formatInstant(a.UpdatedAt),
		Translations: groupTranslations(a),
	}
	if a.EndTime != nil {
		end := formatInstant(*a.EndTime)
		out.EndTime = &end
	}
	return out
}

// groupTranslations collapses per-field translation rows into one entry per
// language, sorted by language so the response is stable. A language is
// reported stale when any of its fields is, because the feed withholds each
// stale field on its own.
//
// Provenance comes from the language's most recently translated field (a
// field with a translated_at beats one without), so a partial re-edit of a
// machine translation reads "edited".
func groupTranslations(a alerts.Alert) []translationJSON {
	byLanguage := make(map[string]*translationJSON, len(a.Translations))
	newest := make(map[string]alerts.Translation, len(a.Translations))
	for _, t := range a.Translations {
		entry, ok := byLanguage[t.Language]
		if !ok {
			entry = &translationJSON{Language: t.Language}
			byLanguage[t.Language] = entry
		}
		if prev, seen := newest[t.Language]; !seen || newerProvenance(t, prev) {
			newest[t.Language] = t
			entry.Status, entry.TranslatedAt = provenanceJSON(t)
		}
		text := t.Text
		switch t.Field {
		case alerts.FieldHeader:
			entry.Header = &text
		case alerts.FieldDescription:
			entry.Description = &text
		}
		if a.TranslationStale(t) {
			entry.Stale = true
		}
	}

	// make, not nil: the field is always an array in the response.
	out := make([]translationJSON, 0, len(byLanguage))
	for _, entry := range byLanguage {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Language < out[j].Language })
	return out
}

// newerProvenance reports whether t's provenance supersedes prev's. When both
// rows share the same timestamp (such as a partial edit within the same
// whole-second SQLite tick, or when both timestamps are nil), "edited" outranks
// "machine" and any known status outranks unknown so the result does not
// depend on SQL field ordering.
func newerProvenance(t, prev alerts.Translation) bool {
	switch {
	case t.TranslatedAt == nil && prev.TranslatedAt == nil:
		return provenanceRank(t.Status) > provenanceRank(prev.Status)
	case t.TranslatedAt == nil:
		return false
	case prev.TranslatedAt == nil:
		return true
	case t.TranslatedAt.Equal(*prev.TranslatedAt):
		return provenanceRank(t.Status) > provenanceRank(prev.Status)
	default:
		return t.TranslatedAt.After(*prev.TranslatedAt)
	}
}

func provenanceRank(status string) int {
	switch status {
	case alerts.TranslationEdited:
		return 2
	case alerts.TranslationMachine:
		return 1
	default:
		return 0
	}
}

// provenanceJSON renders one row's provenance; unknown is null.
func provenanceJSON(t alerts.Translation) (status, translatedAt *string) {
	if t.Status != "" {
		s := t.Status
		status = &s
	}
	if t.TranslatedAt != nil {
		at := formatInstant(*t.TranslatedAt)
		translatedAt = &at
	}
	return status, translatedAt
}

// formatInstant renders a stored instant as RFC 3339 UTC (design spec §5).
func formatInstant(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// parseInstantJSON requires an explicit UTC offset, exactly as the CLI's
// parseInstant does. A naive datetime is rejected rather than guessed at:
// interpreting it in the server's local zone would place an alert hours from
// where the author meant, and the regions directory carries no timezone to
// fall back on. The error names the region's configured zone so the author
// knows which offset to write.
//
// This duplicates two lines of the CLI's logic because that copy lives in
// cmd/sidecar-admin and cannot be imported; each side's error copy is written
// for its own audience anyway.
func parseInstantJSON(s string, region regions.Region) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		// An empty Timezone is a region nobody has configured yet (the
		// directory sync stores ""), and "region 16 is configured as :"
		// would read like a truncated sentence rather than the fact it is.
		zone := fmt.Sprintf("region %d is configured as %s", region.ID, region.Timezone)
		if region.Timezone == "" {
			zone = fmt.Sprintf("region %d has no configured timezone", region.ID)
		}
		return time.Time{}, fmt.Errorf(
			"%q must be RFC 3339 with an explicit offset (e.g. 2026-08-15T14:00:00-07:00); "+
				"%s: %w", s, zone, err)
	}
	return t.UTC(), nil
}

// pathLanguage parses and normalizes the {lang} path wildcard.
//
// A tag that normalizes to nothing -- ".../translations/%20" is the only way
// to spell it, since {lang} cannot match an empty path segment -- is rejected
// rather than passed on. An empty language would otherwise store a translation
// row with no language tag at all, which the feed would then emit as an
// unlabelled alternative to the English text. Both translation handlers use
// this, so identical input gets an identical answer from each: the alternative
// (PUT rejecting it, DELETE reporting 404 because it matched no rows) is a
// difference with no meaning behind it.
//
// English is rejected the same way: the alert's own header and description
// are the English text, and the schema refuses an "en" translation row with a
// CHECK constraint. Without this check that refusal reached storeError and
// came back as a 500 for what is a client mistake.
func pathLanguage(r *http.Request) (string, error) {
	raw := r.PathValue("lang")
	language := alerts.NormalizeLanguage(raw)
	if language == "" {
		return "", fmt.Errorf("invalid language %q: must be a BCP-47 tag such as es", raw)
	}
	if language == "en" {
		return "", fmt.Errorf("invalid language %q: must be a non-English BCP-47 tag; edit the alert's header and description for English", raw)
	}
	return language, nil
}
