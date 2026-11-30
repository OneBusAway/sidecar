package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/OneBusAway/sidecar/internal/errreport"
	"github.com/OneBusAway/sidecar/internal/weather"
)

// forecastJSON is the wire shape from openapi.yaml's WeatherForecast schema.
// The region fields are assembled per request rather than cached, so a
// renamed region is correct immediately.
type forecastJSON struct {
	Latitude         float64              `json:"latitude"`
	Longitude        float64              `json:"longitude"`
	RegionIdentifier int64                `json:"region_identifier"`
	RegionName       string               `json:"region_name"`
	RetrievedAt      string               `json:"retrieved_at"`
	Units            string               `json:"units"`
	TodaySummary     string               `json:"today_summary"`
	CurrentForecast  weather.Conditions   `json:"current_forecast"`
	HourlyForecast   []weather.Conditions `json:"hourly_forecast"`
}

// weatherHandler serves the regional forecast.
type weatherHandler struct {
	deps Deps
}

// forecast serves GET /api/v1/regions/{regionId}/weather.
//
// Every provider or configuration failure is a 403, per spec §9: shipped apps
// treat any non-200 as "hide the weather UI", and 403 is the code they have
// been tested against. A 404 would tell the app the region does not exist,
// which is a different and false claim. A region store failure is a 500,
// through resolveRegion and writeServerError.
func (h *weatherHandler) forecast(w http.ResponseWriter, r *http.Request) {
	region, ok := resolveRegion(w, r, h.deps)
	if !ok {
		return
	}
	ctx := r.Context()

	// Warn, not Error, for the same reason ErrNoProvider below is: a region
	// the directory supplies no usable bounds for has no centroid on every
	// single request, so logging this at Error would emit one page-worthy
	// line per rider request, forever, for a condition no operator action on
	// this server can clear.
	if region.Centroid == nil {
		h.deps.Logger.Warn("httpapi: weather unavailable, region has no centroid", "region_id", region.ID)
		h.writeUnavailable(w)
		return
	}

	snap, err := h.deps.Weather.Snapshot(ctx, *region.Centroid)
	if err != nil {
		// ErrNoProvider gets its own message and stays at Warn: it fires on
		// every request to an unconfigured deployment, and the boot-time
		// warning (cmd/sidecar) already told the operator once. Everything
		// else routes through errreport.CancelLevel like vehicles.go, so a
		// client disconnecting mid-request (context.Canceled from cache.Get)
		// is routine traffic, not a page-worthy Error.
		switch {
		case errors.Is(err, weather.ErrNoProvider):
			h.deps.Logger.Warn("httpapi: weather not configured", "region_id", region.ID)
		default:
			h.deps.Logger.Log(ctx, errreport.CancelLevel(ctx, err), "httpapi: weather fetch", "region_id", region.ID, "err", err)
		}
		h.writeUnavailable(w)
		return
	}

	writeJSON(w, h.deps.Logger, http.StatusOK, forecastJSON{
		Latitude:         region.Centroid.Lat,
		Longitude:        region.Centroid.Lon,
		RegionIdentifier: region.ID,
		RegionName:       region.Name,
		RetrievedAt:      snap.RetrievedAt.UTC().Format(time.RFC3339),
		Units:            snap.Units,
		TodaySummary:     snap.TodaySummary,
		CurrentForecast:  snap.Current,
		HourlyForecast:   snap.Hourly,
	})
}

// writeUnavailable is the 403 contract. The body is ignored by clients; an
// empty object is valid JSON for one that decodes before checking status.
func (h *weatherHandler) writeUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	if _, err := w.Write([]byte("{}")); err != nil {
		h.deps.Logger.Warn("httpapi: write 403 body", "err", err)
	}
}
