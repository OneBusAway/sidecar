package httpapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
)

// ghostBusReportJSON is one ghost bus report, in full (design spec section
// 5, region API keys and admin API spec). It carries every ghostbus.Report
// field: ServiceDate, ScheduledArrivalAt, PredictedArrivalAt and
// PredictionLastUpdatedAt are OBA identifiers and dedupe keys, not
// instants, so they cross the wire as the epoch-millisecond integers they
// arrived as -- reformatting one as RFC 3339 would break the dedupe key.
// CreatedAt and SnapshotCapturedAt are real instants and go through
// formatInstant.
//
// PublicID's wire name is "public_identifier", matching the CSV export's
// first column and the ghost_bus_reports.public_identifier column, NOT the
// "public_id" survey responses use for the same concept: this family has
// no repo-wide convention to match (the survey CSV export even uses a
// third name, response_id, for its own public id), so within this family
// the CSV and the admin JSON name the same value the same way. This
// endpoint is unreleased and OBACloud will consume it (design spec section
// 7), so the name is picked once here rather than changed later as a
// breaking change.
type ghostBusReportJSON struct {
	ID                       int64           `json:"id"`
	RegionID                 int64           `json:"region_id"`
	PublicID                 string          `json:"public_identifier"`
	UserIdentifier           string          `json:"user_identifier"`
	TripIdentifier           string          `json:"trip_identifier"`
	ServiceDate              int64           `json:"service_date"`
	RouteIdentifier          string          `json:"route_identifier"`
	StopIdentifier           string          `json:"stop_identifier"`
	VehicleIdentifier        string          `json:"vehicle_identifier"`
	StopSequence             *int64          `json:"stop_sequence"`
	Predicted                *bool           `json:"predicted"`
	ScheduleDeviationMinutes *int64          `json:"schedule_deviation_minutes"`
	WaitDurationMinutes      int64           `json:"wait_duration_minutes"`
	Comment                  string          `json:"comment"`
	UserLatitude             *float64        `json:"user_latitude"`
	UserLongitude            *float64        `json:"user_longitude"`
	ScheduledArrivalAt       *int64          `json:"scheduled_arrival_at"`
	PredictedArrivalAt       *int64          `json:"predicted_arrival_at"`
	PredictionLastUpdatedAt  *int64          `json:"prediction_last_updated_at"`
	SnapshotStatus           string          `json:"snapshot_status"`
	SnapshotJSON             json.RawMessage `json:"snapshot_json"`
	SnapshotCapturedAt       *string         `json:"snapshot_captured_at"`
	SnapshotAttempts         int64           `json:"snapshot_attempts"`
	CreatedAt                string          `json:"created_at"`
}

// toGhostBusReportJSON renders a stored report. SnapshotJSON is emitted as
// the raw captured document (via json.RawMessage) when it parses, and as
// null when the column is empty or holds something that is not valid
// JSON: the stored column is the source of truth, and a malformed document
// degrades the response to null rather than failing it outright, matching
// WriteReportsCSV's own posture on the same column (see reportRow in
// internal/ghostbus/csv.go).
func toGhostBusReportJSON(r ghostbus.Report) ghostBusReportJSON {
	out := ghostBusReportJSON{
		ID: r.ID, RegionID: r.RegionID, PublicID: r.PublicID,
		UserIdentifier: r.UserIdentifier, TripIdentifier: r.TripIdentifier, ServiceDate: r.ServiceDate,
		RouteIdentifier: r.RouteIdentifier, StopIdentifier: r.StopIdentifier, VehicleIdentifier: r.VehicleIdentifier,
		StopSequence: r.StopSequence, Predicted: r.Predicted,
		ScheduleDeviationMinutes: r.ScheduleDeviationMinutes,
		WaitDurationMinutes:      r.WaitDurationMinutes, Comment: r.Comment,
		UserLatitude: r.UserLatitude, UserLongitude: r.UserLongitude,
		ScheduledArrivalAt: r.ScheduledArrivalAt, PredictedArrivalAt: r.PredictedArrivalAt,
		PredictionLastUpdatedAt: r.PredictionLastUpdatedAt,
		SnapshotStatus:          r.SnapshotStatus, SnapshotAttempts: r.SnapshotAttempts,
		CreatedAt: formatInstant(r.CreatedAt),
	}
	if r.SnapshotJSON != "" && json.Valid([]byte(r.SnapshotJSON)) {
		out.SnapshotJSON = json.RawMessage(r.SnapshotJSON)
	}
	if r.SnapshotCapturedAt != nil {
		s := formatInstant(*r.SnapshotCapturedAt)
		out.SnapshotCapturedAt = &s
	}
	return out
}

// parseSinceQuery reads the existing lower-bound-only report filter.
func parseSinceQuery(r *http.Request) (int64, error) {
	window, err := ghostbus.ParseExportWindow(r.URL.Query().Get("since"), "")
	return window.Since, err
}

func parseGhostBusExportWindow(r *http.Request) (ghostbus.ExportWindow, error) {
	query := r.URL.Query()
	before := query.Get("before")
	if before == "" {
		since, err := parseSinceQuery(r)
		return ghostbus.ExportWindow{Since: since}, err
	}
	return ghostbus.ParseExportWindow(query.Get("since"), before)
}

// adminGhostBusHandler serves the read-only ghost bus report endpoints
// (region API keys and admin API design spec section 5): the JSON list, the
// CSV export, and the single-report lookup by public id. There is
// deliberately no write surface here -- reports are rider-submitted, and
// the rider-facing create route and its 422 already_reported contract are
// untouched by this family.
type adminGhostBusHandler struct {
	deps Deps
}

// list handles GET /api/admin/v1/regions/{regionId}/ghost_bus_reports.
func (h *adminGhostBusHandler) list(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	window, err := parseGhostBusExportWindow(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	limit, err := pageLimit(r, h.deps.adminListCap())
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	list, err := h.listReports(w, r, region.ID, window, limit)
	if err != nil {
		if errors.Is(err, errBadPaging) || errors.Is(err, errGhostBusReportOrder) {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
			return
		}
		serverErrorJSON(r.Context(), w, h.deps.Logger, "list ghost bus reports", err)
		return
	}
	out := make([]ghostBusReportJSON, 0, len(list))
	for _, rep := range list {
		out = append(out, toGhostBusReportJSON(rep))
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

type ghostBusTripCountJSON struct {
	TripIdentifier string `json:"trip_identifier"`
	ServiceDate    int64  `json:"service_date"`
	ReportCount    int    `json:"report_count"`
}

// tripCounts ranks trip instances by reports for the region's selected window.
func (h *adminGhostBusHandler) tripCounts(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	window, err := parseGhostBusExportWindow(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	maxRows := h.deps.adminListCap()
	limit, offset, err := offsetPage(r, maxRows, maxRows)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	counts, err := h.deps.GhostBus.TripReportCounts(r.Context(), region.ID, window)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "count ghost bus reports by trip", err)
		return
	}
	out := make([]ghostBusTripCountJSON, 0, len(counts))
	for trip, count := range counts {
		out = append(out, ghostBusTripCountJSON{
			TripIdentifier: trip.TripIdentifier, ServiceDate: trip.ServiceDate, ReportCount: count,
		})
	}
	slices.SortFunc(out, func(a, b ghostBusTripCountJSON) int {
		if result := cmp.Compare(b.ReportCount, a.ReportCount); result != 0 {
			return result
		}
		if result := cmp.Compare(b.ServiceDate, a.ServiceDate); result != 0 {
			return result
		}
		return cmp.Compare(a.TripIdentifier, b.TripIdentifier)
	})
	setTotalCount(w, int64(len(out)))
	start := min(offset, len(out))
	end := start + min(limit, len(out)-start)
	writeJSON(w, h.deps.Logger, http.StatusOK, out[start:end])
}

var errGhostBusReportOrder = errors.New("order must be asc or desc")

func (h *adminGhostBusHandler) listReports(w http.ResponseWriter, r *http.Request, regionID int64, window ghostbus.ExportWindow, limit int) ([]ghostbus.Report, error) {
	var list []ghostbus.Report
	var err error
	var cursorOf func(ghostbus.Report) string
	switch r.URL.Query().Get("order") {
	case "", "asc":
		after, cursorErr := idCursor(r)
		if cursorErr != nil {
			return nil, cursorErr
		}
		list, err = h.deps.GhostBus.ListForExportPage(r.Context(), regionID, window, after, limit+1)
		cursorOf = func(rep ghostbus.Report) string { return strconv.FormatInt(rep.ID, 10) }
	case "desc":
		created, id, cursorErr := parseCreatedCursor(r.URL.Query().Get("cursor"))
		if cursorErr != nil {
			return nil, cursorErr
		}
		cursor := ghostbus.ReportCursor{CreatedAtUnix: created, ID: id}
		list, err = h.deps.GhostBus.ListRecentPage(r.Context(), regionID, window, cursor, limit+1)
		cursorOf = func(rep ghostbus.Report) string { return formatCreatedCursor(rep.CreatedAt.Unix(), rep.ID) }
	default:
		return nil, errGhostBusReportOrder
	}
	if err != nil {
		return nil, err
	}
	return trimPage(w, list, limit, cursorOf), nil
}

// csv handles GET /api/admin/v1/regions/{regionId}/ghost_bus_reports.csv.
//
// The filename is fixed and server-generated (writeCSVHeaders), matching
// every other CSV export in this API: nothing rider-supplied reaches a
// Content-Disposition header.
func (h *adminGhostBusHandler) csv(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	window, err := parseGhostBusExportWindow(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	// Read trip_report_count and all CSV pages inside a single read snapshot so a
	// report inserted mid-export cannot land in a later page with count 0; the
	// first page is fetched before headers commit so an upfront store failure
	// still returns a clean 500.
	pageSize := h.deps.adminListCap()
	var headersSent bool
	var wroteError bool
	err = h.deps.GhostBus.ExportWindowSnapshot(r.Context(), region.ID, window, func(counts map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
		first, pageErr := nextPage(0, pageSize)
		if pageErr != nil {
			serverErrorJSON(r.Context(), w, h.deps.Logger, "list ghost bus reports", pageErr)
			wroteError = true
			return pageErr
		}
		writeCSVHeaders(w, fmt.Sprintf("ghost-bus-reports-%d.csv", region.ID))
		headersSent = true
		return ghostbus.StreamReportsCSV(w, region, counts, func(yield func([]ghostbus.Report) error) error {
			page := first
			for {
				if yieldErr := yield(page); yieldErr != nil {
					return yieldErr
				}
				if len(page) < pageSize {
					return nil
				}
				next, nextErr := nextPage(page[len(page)-1].ID, pageSize)
				if nextErr != nil {
					return nextErr
				}
				page = next
			}
		})
	})
	if err != nil {
		if wroteError {
			return
		}
		if !headersSent {
			serverErrorJSON(r.Context(), w, h.deps.Logger, "export ghost bus reports", err)
			return
		}
		h.deps.Logger.Warn("httpapi: write ghost bus reports csv", "err", err)
	}
}

// get handles
// GET /api/admin/v1/regions/{regionId}/ghost_bus_reports/{publicId}.
func (h *adminGhostBusHandler) get(w http.ResponseWriter, r *http.Request) {
	rep, ok := loadReport(w, r, h.deps)
	if !ok {
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, toGhostBusReportJSON(rep))
}
