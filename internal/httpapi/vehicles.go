package httpapi

import (
	"errors"
	"net/http"

	"github.com/OneBusAway/sidecar/internal/obaapi"
)

// vehiclesHandler serves the fuzzy vehicle-id search.
type vehiclesHandler struct {
	deps Deps
}

// search serves GET /api/v1/regions/{regionId}/vehicles.
func (h *vehiclesHandler) search(w http.ResponseWriter, r *http.Request) {
	region, ok := resolveRegion(w, r, h.deps)
	if !ok {
		return
	}
	ctx := r.Context()

	query := r.URL.Query()
	matches, err := h.deps.Vehicles.Search(ctx, region, query.Get("query"), query.Get("agency_id"))
	if err != nil {
		// 502, not an empty 200: an empty list is indistinguishable from "no
		// such vehicle", so a rider searching for a bus that exists would be
		// told, confidently, that it does not.
		//
		// ErrNotConfigured gets its own message and stays at Warn, exactly as
		// weather.ErrNoProvider does in weather.go: it fires on every request
		// to a deployment with no key for this region, and the boot-time
		// warning (cmd/sidecar) already told the operator once. Logging it at
		// Error would emit one page-worthy line per keystroke.
		switch {
		case errors.Is(err, obaapi.ErrNotConfigured):
			h.deps.Logger.Warn("httpapi: vehicle search not configured", "region_id", region.ID)
		default:
			// A client disconnecting mid-request surfaces as context.Canceled
			// from cache.Get (the upstream fetch itself is detached from the
			// caller): routine traffic on a search-as-you-type endpoint, so
			// Warn. A DeadlineExceeded can only be the upstream's own timeout
			// or a cache budget elapsing -- a real failure, so Error, except
			// for the replays of it that follow (see upstreamLogLevel).
			h.deps.Logger.Log(ctx, upstreamLogLevel(ctx, err), "httpapi: vehicle search", "region_id", region.ID, "err", err)
		}
		w.WriteHeader(http.StatusBadGateway)
		return
	}

	writeJSON(w, h.deps.Logger, http.StatusOK, matches)
}
