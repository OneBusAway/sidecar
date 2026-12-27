package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
)

// Key status words for regionJSON.OBAAPIKey. The key itself is never sent: a
// value echoed into a JSON response lands in the SPA's memory, the browser's
// devtools, and any HAR file attached to a bug report, and no admin workflow
// needs to read one back.
const (
	keyStatusRegion  = "region"  // this region carries its own key
	keyStatusDefault = "default" // empty column, process default present
	keyStatusNone    = "none"    // nothing configured; calls will fail
)

// regionJSON is the response shape for one region (design spec §5).
// DefaultAgencyID, Timezone and the OBA API key are the three locally-managed
// fields: the regions directory carries none of them, and the periodic refresh
// must never overwrite them. OBAAPIKey is a status word, never the key itself
// -- see the keyStatus* constants.
type regionJSON struct {
	ID                       int64    `json:"id"`
	Name                     string   `json:"name"`
	OBABaseURL               string   `json:"oba_base_url"`
	SidecarBaseURL           string   `json:"sidecar_base_url"`
	Language                 string   `json:"language"`
	Active                   bool     `json:"active"`
	DefaultAgencyID          string   `json:"default_agency_id"`
	Timezone                 string   `json:"timezone"`
	Latitude                 *float64 `json:"latitude"`
	Longitude                *float64 `json:"longitude"`
	OBAAPIKey                string   `json:"oba_api_key"`
	DirectorySyncedAt        *string  `json:"directory_synced_at,omitempty"`
	InLatestDirectoryRefresh *bool    `json:"in_latest_directory_refresh,omitempty"`
}

// patchRegionRequest is the PATCH /regions/{regionId} body. Fields are pointers so
// an omitted one leaves the stored column unchanged inside PatchLocalFields.
type patchRegionRequest struct {
	DefaultAgencyID *string `json:"default_agency_id"`
	Timezone        *string `json:"timezone"`
	// OBAAPIKey is write-only. A nil pointer means unchanged; a pointer to
	// "" clears the key and restores the process-default fallback.
	OBAAPIKey *string `json:"oba_api_key"`
}

// adminRegionsHandler serves the authenticated region endpoints. Regions
// themselves come from the directory, so there is no create or delete here --
// only the three locally-managed fields are editable.
type adminRegionsHandler struct {
	deps Deps
}

// list handles GET /api/admin/v1/regions.
func (h *adminRegionsHandler) list(w http.ResponseWriter, r *http.Request) {
	list, err := h.deps.Regions.List(r.Context())
	if err != nil {
		writeStoreError(r.Context(), w, h.deps.Logger, "list regions", err)
		return
	}
	includeDirectory := r.URL.Query().Get("include") == "directory"
	var latestRefresh time.Time
	if includeDirectory {
		for _, reg := range list {
			if reg.DirectorySyncedAt.After(latestRefresh) {
				latestRefresh = reg.DirectorySyncedAt
			}
		}
	}
	out := make([]regionJSON, 0, len(list))
	for _, reg := range list {
		item := toRegionJSON(reg, h.deps.OBADefaultKeySet)
		if includeDirectory && !reg.DirectorySyncedAt.IsZero() {
			syncedAt := formatInstant(reg.DirectorySyncedAt)
			inLatest := reg.DirectorySyncedAt.Equal(latestRefresh)
			item.DirectorySyncedAt = &syncedAt
			item.InLatestDirectoryRefresh = &inLatest
		}
		out = append(out, item)
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

// get handles GET /api/admin/v1/regions/{regionId}. It is one of the two
// region-family endpoints a region key may call -- PATCH on the same path is
// the other, and GET /regions, the cross-region list, is operator-only. It
// carries "features" so a consumer
// can distinguish "this family is not enabled here" from a 404 on a route
// that was never registered (design spec section 5.1).
func (h *adminRegionsHandler) get(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	item := toRegionJSON(region, h.deps.OBADefaultKeySet)
	if r.URL.Query().Get("include") == "directory" && !region.DirectorySyncedAt.IsZero() {
		syncedAt := formatInstant(region.DirectorySyncedAt)
		item.DirectorySyncedAt = &syncedAt
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, regionDetailJSON{
		regionJSON: item,
		Features:   adminFeatures(h.deps),
	})
}

// regionDetailJSON is regionJSON plus the deployment's feature list. It is
// only ever returned by the single-region endpoint; the list endpoint keeps
// the flat shape, because features are a property of the deployment rather
// than of any one region.
type regionDetailJSON struct {
	regionJSON
	Features []string `json:"features"`
}

// patch handles PATCH /api/admin/v1/regions/{regionId}.
//
// The region comes from the scope middleware, so an unknown id was already
// answered with the scope's single 404 -- never an implicit insert, since
// regions come from the directory and SetLocalFields on a missing row would
// report success while writing nothing.
func (h *adminRegionsHandler) patch(w http.ResponseWriter, r *http.Request) {
	current, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	id := current.ID

	var req patchRegionRequest
	if decodeErr := decodeJSON(w, r, maxAdminBody, &req); decodeErr != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, decodeErr.Error())
		return
	}
	if req.DefaultAgencyID == nil && req.Timezone == nil && req.OBAAPIKey == nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
			"provide default_agency_id, timezone, and/or oba_api_key")
		return
	}

	ctx := r.Context()
	var patch regions.LocalFieldPatch
	if req.DefaultAgencyID != nil {
		// An empty value is allowed: it clears the default, after which
		// creating an alert for this region requires an explicit agency_id.
		agencyID := *req.DefaultAgencyID
		if agencyID != "" && strings.TrimSpace(agencyID) == "" {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
				`default_agency_id must not be whitespace only; send "" to clear it`)
			return
		}
		patch.DefaultAgencyID = &agencyID
	}

	if req.Timezone != nil {
		if tzErr := validateTimezone(*req.Timezone); tzErr != nil {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest, tzErr.Error())
			return
		}
		tz := *req.Timezone
		patch.Timezone = &tz
	}

	// A nil OBAAPIKey leaves the column untouched. An explicit "" clears it.
	// The key is trimmed the way the SPA and `region set --oba-api-key-stdin`
	// already trim it: a pasted trailing newline would otherwise be sent to
	// OBA, and a whitespace-only key would shadow the server default while
	// GET reports the region as having its own key.
	if req.OBAAPIKey != nil {
		if *req.OBAAPIKey != "" && strings.TrimSpace(*req.OBAAPIKey) == "" {
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
				`oba_api_key must not be whitespace only; send "" to clear it`)
			return
		}
		trimmed := strings.TrimSpace(*req.OBAAPIKey)
		switch trimmed {
		case keyStatusRegion, keyStatusDefault, keyStatusNone:
			writeJSONError(w, h.deps.Logger, http.StatusBadRequest,
				"oba_api_key must be the key itself, not the status word a GET returns")
			return
		}
		patch.OBAAPIKey = &trimmed
	}

	updated, err := h.deps.Regions.PatchLocalFields(ctx, id, patch, h.deps.Now())
	if err != nil {
		writeStoreError(r.Context(), w, h.deps.Logger, "set region local fields", err)
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, toRegionJSON(updated, h.deps.OBADefaultKeySet))
}

// validateTimezone rejects the two values time.LoadLocation accepts but this
// system must not store, along with ordinary typos.
//
// LoadLocation returns a nil error for both "" and "Local": storing "" would
// silently blank a configured zone, and "Local" would resolve to whatever zone
// the server process happens to run in -- exactly the machine-local dependence
// the design bans everywhere else, and invisible once written. Validating here
// puts the error at the point of the mistake rather than in a timestamp error
// message weeks later.
func validateTimezone(tz string) error {
	switch tz {
	case "":
		return fmt.Errorf("timezone must not be empty; pass an IANA zone name such as America/Los_Angeles")
	case "Local":
		return fmt.Errorf("timezone %q is machine-dependent; use an explicit IANA zone name", tz)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	return nil
}

// toRegionJSON renders a stored region for the API. defaultKeySet is whether
// the process itself was started with an OBA API key, which is what turns an
// empty region column into "default" rather than "none".
func toRegionJSON(r regions.Region, defaultKeySet bool) regionJSON {
	out := regionJSON{
		ID:              r.ID,
		Name:            r.Name,
		OBABaseURL:      r.OBABaseURL,
		SidecarBaseURL:  r.SidecarBaseURL,
		Language:        r.Language,
		Active:          r.Active,
		DefaultAgencyID: r.DefaultAgencyID,
		Timezone:        r.Timezone,
		OBAAPIKey:       keyStatusNone,
	}
	if r.Centroid != nil {
		lat, lon := r.Centroid.Lat, r.Centroid.Lon
		out.Latitude, out.Longitude = &lat, &lon
	}
	switch {
	case r.OBAAPIKey != "":
		out.OBAAPIKey = keyStatusRegion
	case defaultKeySet:
		out.OBAAPIKey = keyStatusDefault
	}
	return out
}
