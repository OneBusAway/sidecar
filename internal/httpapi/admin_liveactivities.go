package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
)

// liveActivityStaleAfter is when an active subscription counts as stale on
// the admin console, measured from its last push or, before the first, from
// its registration (a row registered seconds ago is not overdue yet):
// liveactivities.KeepaliveInterval is 55s and the updater
// runs once a minute, so a row not pushed in over two minutes has missed at
// least two cycles -- the keepalive is wedged, not jittering. It is the
// threshold OBACloud's push console used (Dashboards::PushConsole
// STALE_AFTER).
const liveActivityStaleAfter = 2 * time.Minute

// Live Activity list paging (admin parity contract).
const (
	liveActivityDefaultLimit = 25
	liveActivityMaxLimit     = 200
)

// liveActivitySummaryJSON is one region's live subscriptions right now.
// Production is Active minus Sandbox.
type liveActivitySummaryJSON struct {
	Active     int64 `json:"active"`
	Stale      int64 `json:"stale"`
	Failing    int64 `json:"failing"`
	Sandbox    int64 `json:"sandbox"`
	Production int64 `json:"production"`
}

// liveActivityJSON is one subscription as the admin API renders it. The
// ActivityKit push token, the activity id and the public token are
// DELIBERATELY ABSENT: this is a hand-written projection of
// liveactivities.LiveActivity, so a field added there cannot start shipping
// a device-addressable secret.
type liveActivityJSON struct {
	ID                  int64   `json:"id"`
	RouteShortName      string  `json:"route_short_name"`
	TripHeadsign        string  `json:"trip_headsign"`
	StopID              string  `json:"stop_id"`
	LastPushedAt        *string `json:"last_pushed_at"`
	ConsecutiveFailures int64   `json:"consecutive_failures"`
	APNSSandbox         bool    `json:"apns_sandbox"`
	ExpiresAt           string  `json:"expires_at"`
	CreatedAt           string  `json:"created_at"`
}

// liveActivitiesJSON is the GET /live_activities body: the summary covers
// every unexpired row in the region, the items are one page of them.
type liveActivitiesJSON struct {
	Summary liveActivitySummaryJSON `json:"summary"`
	Items   []liveActivityJSON      `json:"items"`
}

// adminLiveActivitiesHandler serves the read-only Live Activity snapshot
// (admin parity contract item 1).
type adminLiveActivitiesHandler struct {
	deps Deps
}

func liveActivityPageRequest(r *http.Request) (liveactivities.ActivePageRequest, error) {
	limit, offset, err := offsetPage(r, liveActivityDefaultLimit, liveActivityMaxLimit)
	if err != nil {
		return liveactivities.ActivePageRequest{}, err
	}
	query := r.URL.Query()
	request := liveactivities.ActivePageRequest{Limit: limit, Offset: offset, State: query.Get("state")}
	switch request.State {
	case "", "stale", "failing":
	default:
		return liveactivities.ActivePageRequest{}, errors.New("state must be stale or failing")
	}
	switch query.Get("apns_environment") {
	case "":
	case "sandbox":
		sandbox := true
		request.APNSSandbox = &sandbox
	case "production":
		sandbox := false
		request.APNSSandbox = &sandbox
	default:
		return liveactivities.ActivePageRequest{}, errors.New("apns_environment must be sandbox or production")
	}
	return request, nil
}

// list handles GET /api/admin/v1/regions/{regionId}/live_activities.
func (h *adminLiveActivitiesHandler) list(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	request, err := liveActivityPageRequest(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	now := h.deps.Now()
	page, err := h.deps.LiveActivities.SnapshotWithActive(r.Context(), region.ID, now, now.Add(-liveActivityStaleAfter), request)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "list live activities", err)
		return
	}
	snap := page.Snapshot
	out := liveActivitiesJSON{
		Summary: liveActivitySummaryJSON{
			Active: snap.Active, Stale: snap.Stale, Failing: snap.Failing,
			Sandbox: snap.Sandbox, Production: snap.Active - snap.Sandbox,
		},
		Items: make([]liveActivityJSON, 0, len(page.Activities)),
	}
	for _, la := range page.Activities {
		out.Items = append(out.Items, toLiveActivityJSON(la))
	}
	setTotalCount(w, page.Matching)
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

func toLiveActivityJSON(la liveactivities.LiveActivity) liveActivityJSON {
	out := liveActivityJSON{
		ID: la.ID, RouteShortName: la.RouteShortName, TripHeadsign: la.TripHeadsign, StopID: la.StopID,
		ConsecutiveFailures: la.ConsecutiveFailures, APNSSandbox: la.APNSSandbox,
		ExpiresAt: formatInstant(la.ExpiresAt), CreatedAt: formatInstant(la.CreatedAt),
	}
	if la.LastPushedAt != nil {
		at := formatInstant(*la.LastPushedAt)
		out.LastPushedAt = &at
	}
	return out
}
