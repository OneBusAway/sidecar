package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/OneBusAway/sidecar/internal/alarms"
)

// adminAlarmJSON is one alarm as the admin API renders it (design spec
// section 5.4).
//
// Token and UserPushID are DELIBERATELY ABSENT. They are push credentials,
// not UI data, and this is a hand-written projection rather than a
// marshalled alarms.Alarm precisely so a field added to the domain type
// cannot start shipping them. RegionID is also absent: the route is already
// region-scoped by {regionId}, so it would be redundant on every row.
//
// ServiceDate is epoch MILLISECONDS -- an OBA identifier, not an instant --
// and passes through as an integer. CreatedAt is a real instant and is
// RFC 3339 UTC.
type adminAlarmJSON struct {
	ID              int64                   `json:"id"`
	APIVersion      int                     `json:"api_version"`
	OperatingSystem string                  `json:"operating_system"`
	StopID          string                  `json:"stop_id"`
	TripID          string                  `json:"trip_id"`
	ServiceDate     int64                   `json:"service_date"`
	VehicleID       string                  `json:"vehicle_id"`
	StopSequence    *int64                  `json:"stop_sequence"`
	SecondsBefore   int64                   `json:"seconds_before"`
	Message         string                  `json:"message"`
	FailureCount    int64                   `json:"failure_count"`
	CreatedAt       string                  `json:"created_at"`
	Schedule        *adminAlarmScheduleJSON `json:"schedule,omitempty"`
}

type adminAlarmScheduleJSON struct {
	CheckAfter *string `json:"check_after"`
	Due        bool    `json:"due"`
}

// toAdminAlarmJSON renders a stored alarm for the admin API, deliberately
// leaving Token and UserPushID behind.
func toAdminAlarmJSON(a alarms.Alarm, observedAt *time.Time) adminAlarmJSON {
	out := adminAlarmJSON{
		ID:              a.ID,
		APIVersion:      a.APIVersion,
		OperatingSystem: a.OperatingSystem,
		StopID:          a.StopID,
		TripID:          a.TripID,
		ServiceDate:     a.ServiceDate,
		VehicleID:       a.VehicleID,
		StopSequence:    a.StopSequence,
		SecondsBefore:   a.SecondsBefore,
		Message:         a.Message,
		FailureCount:    a.FailureCount,
		CreatedAt:       formatInstant(a.CreatedAt),
	}
	if observedAt != nil {
		out.Schedule = &adminAlarmScheduleJSON{Due: !a.CheckAfter.After(*observedAt)}
		if !a.CheckAfter.IsZero() {
			checkAfter := formatInstant(a.CheckAfter)
			out.Schedule.CheckAfter = &checkAfter
		}
	}
	return out
}

// adminAlarmsHandler serves the read-only alarm routes (design spec section
// 5.4). There is no write surface here -- alarms are created and deleted
// only through the rider-facing v1/v2 endpoints -- so this handler is a view
// onto rows the push scheduler already owns.
type adminAlarmsHandler struct {
	deps Deps
}

// alarmScheduleTime takes one snapshot of the clock for a row or a list.
func (h *adminAlarmsHandler) alarmScheduleTime(r *http.Request) *time.Time {
	if r.URL.Query().Get("include") != "schedule" {
		return nil
	}
	now := h.deps.Now()
	return &now
}

type adminAlarmSummaryJSON struct {
	Total               int64   `json:"total"`
	Due                 int64   `json:"due"`
	Deferred            int64   `json:"deferred"`
	Failing             int64   `json:"failing"`
	NextDeferredCheckAt *string `json:"next_deferred_check_at"`
}

// summary handles GET /api/admin/v1/regions/{regionId}/alarms/summary.
func (h *adminAlarmsHandler) summary(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	state, err := h.deps.Alarms.QueueSummary(r.Context(), region.ID, h.deps.Now())
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "summarize alarm queue", err)
		return
	}
	out := adminAlarmSummaryJSON{
		Total: state.Total, Due: state.Due, Deferred: state.Total - state.Due, Failing: state.Failing,
	}
	if state.NextDeferredCheck != nil {
		next := formatInstant(*state.NextDeferredCheck)
		out.NextDeferredCheckAt = &next
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

// errBadAlarmOrder rejects an ?order= other than asc or desc.
var errBadAlarmOrder = errors.New(`order must be "asc" or "desc"`)

// errDescWithCursor rejects order=desc on a cursor page: the cursor walks
// ids upward, so newest-first pages with offset.
var errDescWithCursor = errors.New("order=desc pages with limit and offset, not cursor")

// alarmOrder reads ?order=: absent or "asc" is the list's oldest-first id
// order; "desc" is newest created first (the push console's view).
func alarmOrder(r *http.Request) (newestFirst bool, err error) {
	switch r.URL.Query().Get("order") {
	case "", "asc":
		return false, nil
	case "desc":
		if r.URL.Query().Get("cursor") != "" {
			return false, errDescWithCursor
		}
		return true, nil
	default:
		return false, errBadAlarmOrder
	}
}

// list handles GET /api/admin/v1/regions/{regionId}/alarms. It pages by
// cursor (the SC-21 contract) or, with ?offset= or ?order=desc, by offset;
// either way X-Total-Count counts the alarms matching the queue filter.
func (h *adminAlarmsHandler) list(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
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
	newestFirst, err := alarmOrder(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	after, err := idCursor(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	state := alarms.QueueState(r.URL.Query().Get("queue"))
	switch state {
	case alarms.QueueAll, alarms.QueueDue, alarms.QueueDeferred, alarms.QueueFailing:
	default:
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, "queue must be due, deferred, or failing")
		return
	}
	now := h.deps.Now()
	filter := alarms.QueueFilter{State: state, ObservedAt: now}
	var list []alarms.Alarm
	var total int64
	if offsetSet || newestFirst {
		list, total, err = h.deps.Alarms.ListByRegionOffsetWithCount(r.Context(), region.ID, limit, offset, newestFirst, filter)
	} else {
		list, total, err = h.deps.Alarms.ListByRegionPageWithCount(r.Context(), region.ID, after, limit+1, filter)
	}
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "list alarms", err)
		return
	}
	if !offsetSet && !newestFirst {
		list = trimPage(w, list, limit, func(a alarms.Alarm) string { return strconv.FormatInt(a.ID, 10) })
	}
	setTotalCount(w, total)
	// make, not nil: the response is always an array.
	out := make([]adminAlarmJSON, 0, len(list))
	var observedAt *time.Time
	if r.URL.Query().Get("include") == "schedule" {
		observedAt = &now
	}
	for _, a := range list {
		out = append(out, toAdminAlarmJSON(a, observedAt))
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

// get handles GET /api/admin/v1/regions/{regionId}/alarms/{id}.
func (h *adminAlarmsHandler) get(w http.ResponseWriter, r *http.Request) {
	a, ok := loadAlarm(w, r, h.deps)
	if !ok {
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, toAdminAlarmJSON(a, h.alarmScheduleTime(r)))
}
