package httpapi

import (
	"errors"
	"net/http"

	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/pushreg"
)

// pushRegistrationCountJSON reports the full and test-device audiences from
// one snapshot. Activity bands are included only when requested.
type pushRegistrationCountJSON struct {
	audienceCountJSON
	Test     audienceCountJSON                `json:"test"`
	Activity map[string]pushreg.ActivityCount `json:"activity,omitempty"`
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
	counts, activity, err := h.countDetails(r, region.ID)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "count push registrations", err)
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, pushRegistrationCountJSON{
		audienceCountJSON: toAudienceCountJSON(counts.All),
		Test:              toAudienceCountJSON(counts.Test),
		Activity:          activity,
	})
}

func (h *adminPushRegsHandler) countDetails(r *http.Request, regionID int64) (pushreg.AudienceCounts, map[string]pushreg.ActivityCount, error) {
	if r.URL.Query().Get("include") != "activity" {
		counts, err := h.deps.PushRegs.CountAudiences(r.Context(), regionID)
		return counts, nil, err
	}
	report, err := h.deps.PushRegs.Activity(r.Context(), regionID, h.deps.Now())
	if err != nil {
		return pushreg.AudienceCounts{}, nil, err
	}
	return report.Audience, map[string]pushreg.ActivityCount{
		"last_7_days":        report.Bands[pushreg.ActivityLastWeek],
		"days_7_to_30":       report.Bands[pushreg.ActivityLastMonth],
		"days_30_to_90":      report.Bands[pushreg.ActivityLastQuarter],
		"older_than_90_days": report.Bands[pushreg.ActivityOlder],
	}, nil
}

// Test-device list paging: OBACloud's modal asks for 100; a region has at
// most a handful of test devices, so the cap is generous headroom.
const (
	testDeviceDefaultLimit = 100
	testDeviceMaxLimit     = 500
)

// tokenSuffix is the one identification a push token gets on the wire
// (deliveries.TokenSuffix): its last characters, never the whole token.
func tokenSuffix(token string) string { return deliveries.TokenSuffix(token) }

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
	request, err := parseTestDevicePage(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	list, total, err := h.deps.PushRegs.ListTestDevicesWithCount(r.Context(), region.ID, request)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "list test devices", err)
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
	setTotalCount(w, total)
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

func parseTestDevicePage(r *http.Request) (pushreg.TestDevicePageRequest, error) {
	limit, offset, err := offsetPage(r, testDeviceDefaultLimit, testDeviceMaxLimit)
	if err != nil {
		return pushreg.TestDevicePageRequest{}, err
	}
	query := r.URL.Query()
	request := pushreg.TestDevicePageRequest{Limit: limit, Offset: offset, Platform: query.Get("platform")}
	if request.Platform != "" && !pushreg.ValidOS(request.Platform) {
		return pushreg.TestDevicePageRequest{}, errors.New("platform must be ios or android")
	}
	switch value := query.Get("apns_sandbox"); value {
	case "":
	case "true", "false":
		sandbox := value == "true"
		request.APNSSandbox = &sandbox
	default:
		return pushreg.TestDevicePageRequest{}, errors.New("apns_sandbox must be true or false")
	}
	return request, nil
}
