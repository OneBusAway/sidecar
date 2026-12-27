package httpapi

import (
	"net/http"

	"github.com/OneBusAway/sidecar/internal/cache"
)

type adminCacheHandler struct {
	deps Deps
}

func (h *adminCacheHandler) status(w http.ResponseWriter, _ *http.Request) {
	out := make(map[string]cache.Stats)
	if h.deps.Weather != nil {
		if weatherStats, enabled := h.deps.Weather.CacheStats(); enabled {
			out["weather"] = weatherStats
		}
	}
	if h.deps.Vehicles != nil {
		out["vehicle_fleet"], out["vehicle_search"] = h.deps.Vehicles.CacheStats()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}
