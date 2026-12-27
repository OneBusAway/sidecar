// Package obaapi is the sidecar's client for the OneBusAway REST API.
//
// It is the only package permitted to import github.com/OneBusAway/go-sdk.
// The SDK's response types are generated, deeply nested, and carry per-field
// JSON metadata on every struct; letting them reach the domain packages would
// make those untestable without the SDK and pin the sidecar to the SDK's type
// layout. Everything crossing this boundary is a flat local type.
package obaapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	oba "github.com/OneBusAway/go-sdk"
	"github.com/OneBusAway/go-sdk/option"
	"github.com/OneBusAway/go-sdk/shared"
	"golang.org/x/sync/errgroup"

	"github.com/OneBusAway/sidecar/internal/httpx"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// ErrNotConfigured means neither the region nor the process supplied an API
// key, so no request was attempted.
var ErrNotConfigured = errors.New("obaapi: region has no API key")

// ErrNotFound means the OBA server answered but knows nothing about this
// trip/stop/date combination -- the alarm-reaper's "trip aged out" signal,
// distinct from transient transport failures which must NOT count toward
// the 3-strike streak (spec §5.3).
var ErrNotFound = errors.New("obaapi: arrival-and-departure not found")

// ErrRejected means the OBA server refused an arrival-and-departure request
// with a 4xx that is a fact about the request itself -- a malformed stop or
// trip id, say -- so repeating it can never succeed. Unlike a transient
// failure it counts toward the alarm reaper's streak (spec §5.3). 401 and
// 403 are deliberately excluded (they are about our API key, and counting
// them would reap every alarm in a region on a key mistake), as are 408 and
// 429 (retry signals).
var ErrRejected = errors.New("obaapi: request rejected by upstream")

// Agency is one transit agency with coverage in a region.
type Agency struct {
	ID   string
	Name string
}

// Vehicle is one vehicle currently reported by an agency's realtime feed.
type Vehicle struct {
	AgencyID   string
	AgencyName string
	VehicleID  string
}

// DepartureQuery keys one arrival-and-departure-for-stop lookup (§5.3).
type DepartureQuery struct {
	StopID       string
	TripID       string
	ServiceDate  int64  // epoch ms
	VehicleID    string // "" = omit
	StopSequence *int64 // nil = omit
}

// Departure is the slice of the OBA response alarms need.
type Departure struct {
	RouteShortName         string // entry value, else references.routes shortName/longName
	TripHeadsign           string // entry value, else references.trips tripHeadsign
	ScheduledDepartureTime int64  // epoch ms
	PredictedDepartureTime int64  // epoch ms; 0 = no realtime
	Predicted              bool
	BoardingDisabled       bool // true only for an explicitly disabled departure
}

// StopArrivalsQuery selects arrivals-and-departures-for-stop's window
// around now, in minutes.
type StopArrivalsQuery struct {
	StopID        string
	MinutesBefore int64
	MinutesAfter  int64
}

// StopArrival is one arrivalsAndDepartures entry (design spec §2.4a). Times
// are epoch ms with 0 meaning absent. HasIdentity reports whether all five
// visit-identity fields (StopID, TripID, RouteID, ServiceDate, StopSequence)
// were present and well-typed upstream AND the three string identifiers
// (StopID, TripID, RouteID) are non-empty: the SDK zero-fills absent fields,
// and StopSequence 0 is a real value (the trip's first stop), so identity
// validity has to travel separately. Entries with incomplete or invalid visit
// identities carry HasIdentity=false so callers keep them independent rather
// than falsely deduplicating distinct arrivals (design spec §2.4).
type StopArrival struct {
	StopID       string
	TripID       string
	RouteID      string
	ServiceDate  int64
	StopSequence int64
	HasIdentity  bool

	LastUpdateTime int64
	RouteShortName string // entry value, else references.routes shortName/longName
	TripHeadsign   string // entry value, else references.trips tripHeadsign
	Predicted      bool

	ScheduledArrivalTime   int64
	PredictedArrivalTime   int64
	ScheduledDepartureTime int64
	PredictedDepartureTime int64
}

// TripDetailsQuery identifies the trip instance a ghost bus report named.
// VehicleID filters status, while RouteID and StopID resolve display names.
type TripDetailsQuery struct {
	TripID      string
	ServiceDate int64  // epoch ms
	VehicleID   string // report's vehicle_identifier; "" = no explicit vehicle filter
	RouteID     string // report's route_identifier; "" = fall back to the trip reference's routeId
	StopID      string // report's stop_identifier; "" = no stop display block
}

// Client reads the OBA REST API for one region at a time. Implementations
// must be safe for concurrent use.
type Client interface {
	// Fleet returns every vehicle currently reported across every agency with
	// coverage in the region, in agencies-with-coverage order then each
	// agency's own response order.
	Fleet(ctx context.Context, region regions.Region) ([]Vehicle, error)

	// ArrivalAndDeparture looks up one trip's arrival/departure at a stop.
	// It returns ErrNotFound when the upstream knows nothing about the
	// trip/stop/date combination, and ErrNotConfigured when the region has
	// no API key.
	ArrivalAndDeparture(ctx context.Context, region regions.Region, q DepartureQuery) (Departure, error)

	// ArrivalsAndDeparturesForStop lists every arrival/departure at a stop
	// inside the query window. ErrNotFound on a 404 or a null/absent body;
	// an empty list is not an error. ErrNotConfigured when the region has
	// no API key.
	ArrivalsAndDeparturesForStop(ctx context.Context, region regions.Region, q StopArrivalsQuery) ([]StopArrival, error)

	// TripDetails fetches trip-details for one trip instance and returns the
	// pruned spec-§2.6 snapshot document. ErrNotFound on a definitive miss
	// (404 or empty entry); ErrNotConfigured when the region has no API key.
	TripDetails(ctx context.Context, region regions.Region, q TripDetailsQuery) (json.RawMessage, error)
}

const (
	// perRequestTimeout bounds one HTTP attempt. The SDK documents its
	// request timeout as per-attempt, spanning neither retries nor the
	// surrounding context, which is why retries are disabled below -- with
	// retries on, one logical call is two attempts plus backoff and no
	// timeout arithmetic holds.
	perRequestTimeout = 4 * time.Second

	// maxRetries is zero deliberately; see perRequestTimeout.
	maxRetries = 0

	// agencyConcurrency bounds the vehicles-for-agency requests in flight at
	// once. With starts spaced by defaultRequestSpacing it binds only when
	// responses are very slow; it remains as a cap, not a pacing mechanism.
	agencyConcurrency = 12
)

// defaultRequestSpacing is the minimum gap between the starts of Fleet's
// upstream requests. The OBA server throttles per API key: a request arriving
// sooner than the key's minApiRequestInterval after the key's previous request
// is refused with 429, and the refused request still resets the key's clock
// (app-modules ApiKeyPermissionServiceImpl.getPermission). Firing every
// agency's vehicles-for-agency call at once therefore failed the whole fetch
// on any key with a nonzero interval -- Sentry SIDECAR-1, region 0 -- and
// because a failed fetch was not cached then, every following keystroke
// repeated the burst and kept the key locked out (the fleet cache now holds a
// failure briefly; see cache.RememberFailures). 250ms is an assumption that
// every region's key interval is at most that; the interval itself is
// configured per key on each OBA server and is not discoverable from here.
//
// A var, not a const, only so this package's tests can zero it; production
// code never assigns it.
var defaultRequestSpacing = 250 * time.Millisecond

// pacer spaces request starts at least gap apart. Each wait counts from the
// previous request's start (the clock runs from newPacer, then restarts as
// each wait returns), so time a request already spent in flight counts toward
// the gap. A gap of zero or less never waits.
type pacer struct {
	gap time.Duration
	t   *time.Timer
}

func newPacer(gap time.Duration) *pacer {
	p := &pacer{gap: gap}
	if gap > 0 {
		p.t = time.NewTimer(gap)
	}
	return p
}

// wait blocks until the next request may start, or returns ctx's error if
// ctx ends first.
func (p *pacer) wait(ctx context.Context) error {
	if p.t == nil {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.t.C:
		p.t.Reset(p.gap)
		return nil
	}
}

func (p *pacer) stop() {
	if p.t != nil {
		p.t.Stop()
	}
}

type client struct {
	defaultKey string
	http       *http.Client
	logger     *slog.Logger

	// requestSpacing is the minimum gap between the starts of Fleet's
	// upstream requests; see defaultRequestSpacing.
	requestSpacing time.Duration

	// sdks memoizes one *oba.Client per (base URL, key) pair. oba.NewClient
	// builds out the SDK's full set of sub-service structs, and
	// ArrivalAndDeparture calls sdkFor on every invocation -- once per
	// pending alarm on the scheduler's 60-second sweep -- so without this a
	// region with N alarms rebuilds N identical clients every cycle. Fleet
	// already builds one and shares it across its agency fan-out; this gives
	// the per-alarm path the same treatment. The key is part of the cache
	// key, so a rotated API key lands on a fresh entry instead of serving a
	// stale client.
	sdkMu sync.Mutex
	sdks  map[string]*oba.Client // cacheKey -> client
}

// New builds a Client. defaultKey is the process-wide fallback used for any
// region that carries no key of its own; it may be empty.
func New(defaultKey string, httpClient *http.Client, logger *slog.Logger) Client {
	return newClient(defaultKey, httpClient, logger, MaxResponseBytes)
}

// CheckAgencyCoverage lists the agencies reported by one region's configured
// upstream. It uses the same key, timeout, and error handling as Fleet without
// also requesting every agency's vehicle positions.
func CheckAgencyCoverage(ctx context.Context, region regions.Region, defaultKey string) ([]Agency, error) {
	client := newClient(defaultKey, http.DefaultClient, nil, MaxResponseBytes)
	sdk, err := client.sdkFor(region)
	if err != nil {
		return nil, err
	}
	return client.agencies(ctx, sdk)
}

// MaxResponseBytes caps any one OBA response body. The region's OBA server
// comes from the regions directory, so it is an external host; the largest
// legitimate response, vehicles-for-agency for a big agency, runs to a few
// MB, and a body past the cap fails the call instead of being decoded into
// memory without bound.
const MaxResponseBytes = 32 << 20

func newClient(defaultKey string, httpClient *http.Client, logger *slog.Logger, maxBody int64) *client {
	if logger == nil {
		logger = slog.Default()
	}
	// The key travels in the query string, so a followed redirect would leak
	// it to the redirect target via Referer; see httpx.NoRedirectClient.
	return &client{
		defaultKey: defaultKey,
		http:       httpx.CapResponseBodies(httpx.NoRedirectClient(httpClient), maxBody),
		logger:     logger,
		sdks:       make(map[string]*oba.Client),

		requestSpacing: defaultRequestSpacing,
	}
}

// sdkFor resolves the region's API key (falling back to the process-wide
// default) and builds an SDK client for its OBA server. ErrNotConfigured
// when neither source supplies a key; no request is attempted.
func (c *client) sdkFor(region regions.Region) (*oba.Client, error) {
	key := region.OBAAPIKey
	if key == "" {
		key = c.defaultKey
	}
	if key == "" {
		return nil, ErrNotConfigured
	}
	// NUL separates the fields so no base URL and key pair can collide with
	// a different pair by concatenation.
	cacheKey := region.OBABaseURL + "\x00" + key
	c.sdkMu.Lock()
	cached, ok := c.sdks[cacheKey]
	c.sdkMu.Unlock()
	if ok {
		return cached, nil
	}

	sdk := oba.NewClient(
		option.WithBaseURL(region.OBABaseURL),
		option.WithAPIKey(key),
		option.WithHTTPClient(c.http),
		option.WithRequestTimeout(perRequestTimeout),
		option.WithMaxRetries(maxRetries),
	)

	c.sdkMu.Lock()
	defer c.sdkMu.Unlock()
	// Re-check under the lock: two goroutines racing the same first lookup
	// must end up sharing one client, so the loser adopts the winner's
	// rather than overwriting it.
	if existing, ok := c.sdks[cacheKey]; ok {
		return existing, nil
	}
	c.sdks[cacheKey] = sdk
	return sdk, nil
}

func (c *client) Fleet(ctx context.Context, region regions.Region) ([]Vehicle, error) {
	sdk, err := c.sdkFor(region)
	if err != nil {
		return nil, err
	}

	agencies, err := c.agencies(ctx, sdk)
	if err != nil {
		return nil, err
	}
	// The agencies-with-coverage request counts against the same per-key
	// throttle as the fan-out below, so the pacer's clock starts once it has
	// answered, not when it was sent: that request usually dials a cold
	// connection (Fleet runs once per fleet TTL, far past any keep-alive),
	// and the DNS/TCP/TLS setup delays its arrival at the server. A clock
	// started at send time would launch the first vehicles-for-agency call,
	// reusing the now-warm connection, less than a gap after the server saw
	// agencies-with-coverage. Its response proves its arrival is behind us.
	pace := newPacer(c.requestSpacing)
	defer pace.stop()

	// Per-agency results are collected into a slice indexed by agency
	// position, not appended as they arrive: parallel completion order is not
	// deterministic and the response must be.
	perAgency := make([][]Vehicle, len(agencies))
	// Counted so an all-agencies-tolerated fetch is observable; see the
	// warning after g.Wait below.
	var tolerated atomic.Int64

	// The concurrency slot is taken before the pacer wait, not inside g.Go:
	// with errgroup.SetLimit, a g.Go blocked on a full group would start its
	// request whenever a slot freed, after the pacer's clock had already
	// restarted, so two slots freeing together would launch two requests
	// back to back and trip the per-key throttle.
	g, gctx := errgroup.WithContext(ctx)
	slots := make(chan struct{}, agencyConcurrency)
	var paceErr error
	for i, agency := range agencies {
		select {
		case slots <- struct{}{}:
		case <-gctx.Done():
			paceErr = gctx.Err()
		}
		if paceErr != nil {
			break
		}
		if paceErr = pace.wait(gctx); paceErr != nil {
			<-slots
			break
		}
		g.Go(func() error {
			defer func() { <-slots }()
			list, err := sdk.VehiclesForAgency.List(gctx, agency.ID, oba.VehiclesForAgencyListParams{})
			if err != nil {
				// An agency listed in agencies-with-coverage but with no
				// realtime feed answers 4xx forever. Failing the whole fetch
				// would take the region's vehicle search down permanently and
				// re-hammer the upstream on every miss. Anything else -- a
				// 5xx, a timeout, a transport error -- is a real failure:
				// caching a fleet with an agency silently missing tells every
				// rider on its routes that their bus does not exist.
				if isClientError(err) {
					tolerated.Add(1)
					c.logger.Warn("obaapi: agency has no vehicle feed",
						"region_id", region.ID, "agency_id", agency.ID, "status", statusOf(err))
					return nil
				}
				return fmt.Errorf("obaapi: vehicles for agency %s in region %d: %w",
					agency.ID, region.ID, redact(err))
			}
			// The 200-null-body shape guarded in ArrivalAndDeparture (a
			// nil response with a nil error) would panic here too; treat
			// it as an empty feed for this agency.
			if list == nil {
				return nil
			}
			out := make([]Vehicle, 0, len(list.Data.List))
			for _, v := range list.Data.List {
				out = append(out, Vehicle{
					AgencyID:   agency.ID,
					AgencyName: agency.Name,
					VehicleID:  v.VehicleID,
				})
			}
			perAgency[i] = out
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	// Dispatch stopped early with no agency failing, so ctx itself ended:
	// return its error rather than a fleet with agencies silently missing.
	if paceErr != nil {
		return nil, paceErr
	}

	// Every agency answered 4xx, so the fleet is empty and vehicle search will
	// return "no such vehicle" for the next 30 minutes (the fleet cache's TTL).
	// That is the honest answer for a region with no realtime API at all --
	// MTA New York advertises supportsObaRealtimeApis: false in the live
	// regions directory -- but it is indistinguishable here from a key that is
	// valid for the discovery API and not the realtime one, where it hides
	// every bus in the region. The 4xx alone cannot tell those apart, so this
	// logs loudly rather than guessing; see the follow-up on the pull request.
	if len(agencies) > 0 && int(tolerated.Load()) == len(agencies) {
		c.logger.Warn("obaapi: every agency declined a vehicle feed; fleet is empty",
			"region_id", region.ID, "agencies", len(agencies))
	}

	total := 0
	for _, vs := range perAgency {
		total += len(vs)
	}
	fleet := make([]Vehicle, 0, total)
	for _, vs := range perAgency {
		fleet = append(fleet, vs...)
	}
	return fleet, nil
}

// routeShortNameFallback resolves a route's display short name: the entry's
// own override when it has one, else the matching references.routes entry's
// shortName, else its longName.
func routeShortNameFallback(routes []shared.ReferencesRoute, routeID, override string) string {
	if override != "" {
		return override
	}
	for _, route := range routes {
		if route.ID == routeID {
			return referenceRouteName(&route)
		}
	}
	return ""
}

func referenceRouteName(route *shared.ReferencesRoute) string {
	if route.ShortName != "" {
		return route.ShortName
	}
	return route.LongName
}

// stopReferenceLabels indexes a stop response only when an entry actually
// needs a fallback. On duplicate IDs the first reference wins, as in the
// single-departure lookup.
func stopReferenceLabels[T any](refs []T, label func(*T) (string, string)) func(string, string) string {
	var byID map[string]string
	return func(id, override string) string {
		if override != "" {
			return override
		}
		if byID == nil {
			byID = make(map[string]string, len(refs))
			for i := range refs {
				key, value := label(&refs[i])
				if _, exists := byID[key]; !exists {
					byID[key] = value
				}
			}
		}
		return byID[id]
	}
}

// tripHeadsignFallback is routeShortNameFallback's sibling for headsigns:
// the entry value when present, else the referenced trip's tripHeadsign.
func tripHeadsignFallback(trips []shared.ReferencesTrip, tripID, override string) string {
	if override != "" {
		return override
	}
	for _, trip := range trips {
		if trip.ID == tripID {
			return trip.TripHeadsign
		}
	}
	return ""
}

func (c *client) ArrivalAndDeparture(ctx context.Context, region regions.Region, q DepartureQuery) (Departure, error) {
	sdk, err := c.sdkFor(region)
	if err != nil {
		return Departure{}, err
	}

	params := oba.ArrivalAndDepartureGetParams{
		TripID:      oba.F(q.TripID),
		ServiceDate: oba.F(q.ServiceDate),
	}
	if q.VehicleID != "" {
		params.VehicleID = oba.F(q.VehicleID)
	}
	if q.StopSequence != nil {
		params.StopSequence = oba.F(*q.StopSequence)
	}

	resp, err := sdk.ArrivalAndDeparture.Get(ctx, q.StopID, params)
	if err != nil {
		// A 404 is the upstream's "no such trip at this stop/date" -- the
		// signal §5.3's reaper counts. Everything else stays a redacted
		// transient error the caller must not count.
		if statusOf(err) == http.StatusNotFound {
			return Departure{}, ErrNotFound
		}
		if isDefinitiveRejection(err) {
			return Departure{}, fmt.Errorf("obaapi: arrival-and-departure in region %d: %w (%w)", region.ID, ErrRejected, redact(err))
		}
		return Departure{}, fmt.Errorf("obaapi: arrival-and-departure in region %d: %w", region.ID, redact(err))
	}

	// The live Puget Sound server answers an unknown trip/service-date with
	// HTTP 200 and the literal body `null`; encoding/json unmarshals that
	// into a nil response pointer with a nil error, so this check must come
	// before any field access or the lookup panics.
	if resp == nil {
		return Departure{}, ErrNotFound
	}
	entry := resp.Data.Entry
	if entry.TripID == "" {
		// A 200 with an empty entry is the same "nothing here" as a 404.
		return Departure{}, ErrNotFound
	}

	return Departure{
		RouteShortName:         routeShortNameFallback(resp.Data.References.Routes, entry.RouteID, entry.RouteShortName),
		TripHeadsign:           tripHeadsignFallback(resp.Data.References.Trips, entry.TripID, entry.TripHeadsign),
		ScheduledDepartureTime: entry.ScheduledDepartureTime,
		PredictedDepartureTime: entry.PredictedDepartureTime,
		Predicted:              entry.Predicted,
		BoardingDisabled:       !entry.JSON.DepartureEnabled.IsNull() && !entry.JSON.DepartureEnabled.IsInvalid() && !entry.DepartureEnabled,
	}, nil
}

// jsonField is the subset of the SDK's internal apijson.Field that this
// package needs to tell "absent/null" apart from "present but zero". The SDK
// keeps apijson.Field in an internal package that cannot be imported, but
// every generated entry struct exposes one JSON metadata field per data
// field with these two methods, so a local interface reaches the same
// information without the import.
type jsonField interface {
	IsNull() bool
	IsInvalid() bool
}

func (c *client) ArrivalsAndDeparturesForStop(ctx context.Context, region regions.Region, q StopArrivalsQuery) ([]StopArrival, error) {
	sdk, err := c.sdkFor(region)
	if err != nil {
		return nil, err
	}
	params := oba.ArrivalAndDepartureListParams{}
	if q.MinutesBefore != 0 {
		params.MinutesBefore = oba.F(q.MinutesBefore)
	}
	if q.MinutesAfter != 0 {
		params.MinutesAfter = oba.F(q.MinutesAfter)
	}
	resp, err := sdk.ArrivalAndDeparture.List(ctx, q.StopID, params)
	if err != nil {
		if statusOf(err) == http.StatusNotFound {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("obaapi: arrivals-and-departures-for-stop in region %d: %w", region.ID, redact(err))
	}
	// Same `null` body hazard as ArrivalAndDeparture: a nil response with a
	// nil error, so this check precedes any field access.
	if resp == nil {
		return nil, ErrNotFound
	}
	routeName := stopReferenceLabels(resp.Data.References.Routes, func(r *shared.ReferencesRoute) (string, string) {
		return r.ID, referenceRouteName(r)
	})
	tripHeadsign := stopReferenceLabels(resp.Data.References.Trips, func(t *shared.ReferencesTrip) (string, string) {
		return t.ID, t.TripHeadsign
	})
	entries := resp.Data.Entry.ArrivalsAndDepartures
	present := func(f jsonField) bool { return !f.IsNull() && !f.IsInvalid() }
	out := make([]StopArrival, 0, len(entries))
	for _, e := range entries {
		j := e.JSON
		shortName := routeName(e.RouteID, e.RouteShortName)
		headsign := tripHeadsign(e.TripID, e.TripHeadsign)
		out = append(out, StopArrival{
			StopID: e.StopID, TripID: e.TripID, RouteID: e.RouteID,
			ServiceDate: e.ServiceDate, StopSequence: e.StopSequence,
			HasIdentity: e.StopID != "" && e.TripID != "" && e.RouteID != "" &&
				present(j.StopID) && present(j.TripID) && present(j.RouteID) &&
				present(j.ServiceDate) && present(j.StopSequence),
			LastUpdateTime: e.LastUpdateTime,
			RouteShortName: shortName, TripHeadsign: headsign,
			Predicted:              e.Predicted,
			ScheduledArrivalTime:   e.ScheduledArrivalTime,
			PredictedArrivalTime:   e.PredictedArrivalTime,
			ScheduledDepartureTime: e.ScheduledDepartureTime,
			PredictedDepartureTime: e.PredictedDepartureTime,
		})
	}
	return out, nil
}

// tripStatusKeys is OBACloud's STATUS_KEYS allow-list, verbatim: the
// forensic subset of a trip-details status block worth storing per report.
var tripStatusKeys = []string{
	"predicted", "vehicleId", "lastUpdateTime", "lastLocationUpdateTime",
	"scheduleDeviation", "phase", "serviceDate", "closestStop",
	"closestStopTimeOffset", "distanceAlongTrip", "totalDistanceAlongTrip",
	"lastKnownLocation", "position", "orientation", "activeTripId",
}

func (c *client) TripDetails(ctx context.Context, region regions.Region, q TripDetailsQuery) (json.RawMessage, error) {
	sdk, err := c.sdkFor(region)
	if err != nil {
		return nil, err // ErrNotConfigured
	}
	// includeSchedule stays at the server default (true) deliberately: the
	// schedule block is what pulls the queried stop into references.stops;
	// disabling it silently blanks the CSV's stop columns (design §2.7).
	var opts []option.RequestOption
	if q.VehicleID != "" {
		// The pinned SDK has no typed field for this trip-details parameter.
		opts = append(opts, option.WithQuery("vehicleId", q.VehicleID))
	}
	resp, err := sdk.TripDetails.Get(ctx, q.TripID, oba.TripDetailGetParams{
		ServiceDate: oba.F(q.ServiceDate),
	}, opts...)
	if err != nil {
		// Mirrors ArrivalAndDeparture: only a 404 is the upstream's
		// definitive "no such trip" signal. isClientError's broader 4xx
		// tolerance is Fleet's "agency permanently has no feed" concept and
		// would misclassify e.g. a 400 as a trip aging out.
		if statusOf(err) == http.StatusNotFound {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("obaapi: trip-details in region %d: %w", region.ID, redact(err))
	}
	// See ArrivalAndDeparture: the live server answers an unknown
	// trip/service-date with HTTP 200 and the literal body `null`, which
	// decodes to a nil response with a nil error. resp.JSON below would
	// panic on a nil resp, so this must come first.
	if resp == nil {
		return nil, ErrNotFound
	}
	return pruneTripSnapshot([]byte(resp.JSON.RawJSON()), q)
}

// pruneTripSnapshot builds the spec-§2.6 snapshot from the RAW response
// JSON. Raw, not the SDK's typed structs, deliberately: every typed status
// field is value-typed, so absence and zero are indistinguishable there --
// and a fabricated zero lastKnownLocation puts the vehicle at Null Island,
// which the CSV would render as kilometers of plausible garbage.
func pruneTripSnapshot(raw []byte, q TripDetailsQuery) (json.RawMessage, error) {
	var doc struct {
		CurrentTime int64 `json:"currentTime"`
		Data        struct {
			Entry      map[string]any `json:"entry"`
			References struct {
				Trips  []map[string]any `json:"trips"`
				Routes []map[string]any `json:"routes"`
				Stops  []map[string]any `json:"stops"`
			} `json:"references"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, ErrNotFound // unparseable body: definitive, not transient
	}
	if len(doc.Data.Entry) == 0 {
		return nil, ErrNotFound // 200-with-null-entry, same as ArrivalAndDeparture
	}
	status := map[string]any{}
	// Preserve the trip and stop reference data even if the reported
	// vehicle cannot be found. A server that ignores the filter can return
	// someone else's location, which would make the exported distance wrong.
	if entryStatus, ok := doc.Data.Entry["status"].(map[string]any); ok &&
		(q.VehicleID == "" || entryStatus["vehicleId"] == q.VehicleID) {
		for _, k := range tripStatusKeys {
			if v, present := entryStatus[k]; present {
				status[k] = v
			}
		}
	}
	snap := map[string]any{"current_time": doc.CurrentTime, "status": status}
	if display := tripDisplayBlock(doc.Data.References.Trips, doc.Data.References.Routes, doc.Data.References.Stops, q); len(display) > 0 {
		snap["display"] = display
	}
	return json.Marshal(snap)
}

// findReference returns the entry in list whose "id" equals id, or nil.
// An empty id never matches -- absent identifiers stay absent.
func findReference(list []map[string]any, id string) map[string]any {
	if id == "" {
		return nil
	}
	for _, m := range list {
		if m["id"] == id {
			return m
		}
	}
	return nil
}

// resolveRouteID prefers the report's own route identifier, falling back
// to the trip reference's routeId (OBACloud's display_block precedence).
func resolveRouteID(reported string, trip map[string]any) string {
	if reported != "" || trip == nil {
		return reported
	}
	v, ok := trip["routeId"].(string)
	if !ok {
		return ""
	}
	return v
}

// putDisplay copies src[srcKey] into display under key when it is present
// and non-empty -- absent stays absent (OBACloud's .compact).
func putDisplay(display, src map[string]any, key, srcKey string) {
	if src == nil {
		return
	}
	if v, ok := src[srcKey]; ok && v != nil && v != "" {
		display[key] = v
	}
}

// tripDisplayBlock resolves human-readable names out of the references:
// best-effort, absent keys simply missing (OBACloud's .compact). The DB
// stores only raw identifiers; without this the CSV could never show route
// names, headsigns, or stop coordinates.
func tripDisplayBlock(trips, routes, stops []map[string]any, q TripDetailsQuery) map[string]any {
	display := map[string]any{}
	trip := findReference(trips, q.TripID)
	putDisplay(display, trip, "headsign", "tripHeadsign")
	route := findReference(routes, resolveRouteID(q.RouteID, trip))
	putDisplay(display, route, "route_short_name", "shortName")
	putDisplay(display, route, "route_long_name", "longName")
	putDisplay(display, route, "route_type", "type")
	stop := findReference(stops, q.StopID)
	putDisplay(display, stop, "stop_name", "name")
	putDisplay(display, stop, "stop_lat", "lat")
	putDisplay(display, stop, "stop_lon", "lon")
	return display
}

// agencies fetches the region's agencies. Names live in the response's
// references block rather than on the list entries (which carry only ids and
// bounding boxes), so one call yields both.
func (c *client) agencies(ctx context.Context, sdk *oba.Client) ([]Agency, error) {
	resp, err := sdk.AgenciesWithCoverage.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("obaapi: agencies with coverage: %w", redact(err))
	}
	// See ArrivalAndDeparture: a 200 with a literal null body decodes to a
	// nil response with a nil error. No agencies is the honest reading.
	if resp == nil {
		return nil, nil
	}

	names := make(map[string]string, len(resp.Data.References.Agencies))
	for _, a := range resp.Data.References.Agencies {
		names[a.ID] = a.Name
	}

	out := make([]Agency, 0, len(resp.Data.List))
	for _, a := range resp.Data.List {
		out = append(out, Agency{ID: a.AgencyID, Name: names[a.AgencyID]})
	}
	return out, nil
}

// redact strips any URL-bearing text from an upstream error. Both a non-2xx
// response and a transport failure carry the full request URL somewhere in
// their message -- *url.Error embeds it directly, and the SDK's *oba.Error
// formats its Error() string as "GET \"<url>\": <status> <text>" -- and
// either one carries the OBA key as a query parameter. An error logged
// verbatim writes the secret to disk, undoing the care taken to keep it out
// of every JSON response. Every branch below must build its own message from
// specific fields rather than ever formatting err itself with %s, %v, or %w:
// doing so would splice the offending Error() string back in.
func redact(err error) error {
	if err == nil {
		return nil
	}
	// *url.Error is checked first, ahead of the context-sentinel check below:
	// net/http's client-Timeout error (and a transport's
	// ResponseHeaderTimeout) is an unexported *http.httpError that satisfies
	// errors.Is(err, context.DeadlineExceeded) while ALSO being wrapped in a
	// key-bearing *url.Error. Checking the sentinel first would return that
	// wrapped error verbatim -- URL, key, and all -- the moment anyone sets a
	// Timeout on the client passed to New or a ResponseHeaderTimeout on its
	// transport. Building the message from urlErr.Op and urlErr.Err (never
	// urlErr itself) strips the URL either way, and %w on urlErr.Err still
	// preserves errors.Is(err, context.DeadlineExceeded) /
	// errors.Is(err, context.Canceled) for callers, so nothing is lost by
	// checking this branch first.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s request failed: %w", urlErr.Op, urlErr.Err)
	}
	// Context cancellation and deadline expiry carry no URL, so the sentinel
	// is safe to return as-is -- and must be, so errors.Is(err,
	// context.Canceled) still works for callers that need to distinguish a
	// shutdown from a real upstream failure. The SDK returns this as a bare
	// sentinel (see requestconfig.Execute's ctx.Err() check after the HTTP
	// call), never wrapped in *url.Error, so it reaches this branch rather
	// than the one above.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if code := statusOf(err); code != 0 {
		return fmt.Errorf("upstream returned status %d", code)
	}
	// The cap's sentinel carries no URL; keep it matchable.
	if errors.Is(err, httpx.ErrResponseTooLarge) {
		return fmt.Errorf("upstream response: %w", httpx.ErrResponseTooLarge)
	}
	return errors.New("upstream request failed")
}

// isDefinitiveRejection reports whether err is a 4xx that says the request
// itself can never succeed (see ErrRejected for the exclusions).
func isDefinitiveRejection(err error) bool {
	switch code := statusOf(err); code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	default:
		return code >= 400 && code < 500
	}
}

// statusOf reports the HTTP status an SDK error carries, or 0.
func statusOf(err error) int {
	var apiErr *oba.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// isClientError reports whether err is a 4xx from the upstream that means
// "this agency permanently has no vehicle feed" rather than a transient
// failure. 408 and 429 are excluded: both are the upstream asking the caller
// to slow down or retry, not a durable fact about the agency, and tolerating
// them would silently drop a rider's bus from the fleet on every rate-limited
// or slow request instead of surfacing the failure.
func isClientError(err error) bool {
	code := statusOf(err)
	if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests {
		return false
	}
	return code >= 400 && code < 500
}
