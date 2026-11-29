package httpapi

import (
	"errors"
	"net/http"
)

// pushRegistrationCountJSON is one region's registration counts (design spec
// section 5.5). The `test` sub-object is a second CountAudience call rather
// than a subtraction, so the two numbers cannot drift against each other:
// audienceCountJSON already exists for the alert-push family (admin_pushes.go),
// and is reused here rather than redefined.
type pushRegistrationCountJSON struct {
	audienceCountJSON
	Test audienceCountJSON `json:"test"`
}

// adminPushRegsHandler serves the read-only push registration count route
// (design spec section 5.5) and the test-device list. There is
// deliberately no token listing: the test-device list shows a suffix only,
// through a hand-written projection, so exposing more has to be a visible,
// deliberate change to this file rather than a field that appeared on a
// struct nobody re-audited.
type adminPushRegsHandler struct {
	deps Deps
}

// count handles GET /api/admin/v1/regions/{regionId}/push_registrations/count.
func (h *adminPushRegsHandler) count(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	all, err := h.deps.PushRegs.CountAudience(r.Context(), region.ID, false)
	if err != nil {
		serverErrorJSON(w, h.deps.Logger, "count push registrations", err)
		return
	}
	test, err := h.deps.PushRegs.CountAudience(r.Context(), region.ID, true)
	if err != nil {
		serverErrorJSON(w, h.deps.Logger, "count test push registrations", err)
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, pushRegistrationCountJSON{
		audienceCountJSON: toAudienceCountJSON(all),
		Test:              toAudienceCountJSON(test),
	})
}

// Test-device list paging: OBACloud's modal asks for 100; a region has at
// most a handful of test devices, so the cap is generous headroom.
const (
	testDeviceDefaultLimit = 100
	testDeviceMaxLimit     = 500
)

// tokenSuffixLen is how much of a push token the admin API ever shows: enough
// for an operator to tell devices apart, never enough to address one.
const tokenSuffixLen = 8

// tokenSuffix is the last tokenSuffixLen characters of a push token. A token
// no longer than that (no real APNs or FCM token is) yields at most half of
// itself, so the suffix can never be the whole token.
func tokenSuffix(token string) string {
	n := tokenSuffixLen
	if len(token) <= tokenSuffixLen {
		n = len(token) / 2
	}
	return token[len(token)-n:]
}

// testDeviceJSON is one test device as the admin API renders it. The token
// is DELIBERATELY ABSENT -- only its suffix is shown -- and this is a
// hand-written projection of pushreg.Registration so a field added there
// cannot start shipping it.
type testDeviceJSON struct {
	ID          int64  `json:"id"`
	Platform    string `json:"platform"`
	Description string `json:"description"`
	Locale      string `json:"locale"`
	APNSSandbox bool   `json:"apns_sandbox"`
	LastSeenAt  string `json:"last_seen_at"`
	CreatedAt   string `json:"created_at"`
	TokenSuffix string `json:"token_suffix"`
}

// errTestDevicesOnly rejects GET /push_registrations without
// test_device=true: the test-device list is the only registration listing
// the admin API offers.
var errTestDevicesOnly = errors.New("only the test-device list is available: pass test_device=true")

// list handles GET /api/admin/v1/regions/{regionId}/push_registrations?test_device=true:
// the region's test devices, most recently seen first, offset-paged, with
// X-Total-Count.
func (h *adminPushRegsHandler) list(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	if r.URL.Query().Get("test_device") != "true" {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, errTestDevicesOnly.Error())
		return
	}
	limit, offset, err := offsetPage(r, testDeviceDefaultLimit, testDeviceMaxLimit)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	total, err := h.deps.PushRegs.CountAudience(r.Context(), region.ID, true)
	if err != nil {
		serverErrorJSON(w, h.deps.Logger, "count test devices", err)
		return
	}
	list, err := h.deps.PushRegs.ListTestDevices(r.Context(), region.ID, limit, offset)
	if err != nil {
		serverErrorJSON(w, h.deps.Logger, "list test devices", err)
		return
	}
	out := make([]testDeviceJSON, 0, len(list))
	for _, reg := range list {
		out = append(out, testDeviceJSON{
			ID: reg.ID, Platform: reg.OperatingSystem, Description: reg.Description, Locale: reg.Locale,
			APNSSandbox: reg.APNSSandbox, LastSeenAt: formatInstant(reg.LastSeenAt),
			CreatedAt: formatInstant(reg.CreatedAt), TokenSuffix: tokenSuffix(reg.Token),
		})
	}
	setTotalCount(w, total.Total)
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}
