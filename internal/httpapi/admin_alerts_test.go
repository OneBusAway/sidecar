package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/apikey"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/gateway"
	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlite"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

// The three seeded regions. Region 0 is deliberately one of them: it is a real
// region (Tampa Bay), so every "absent" sentinel in this API has to be
// something other than zero, and only a fixture that actually uses region 0
// can catch a handler that confuses the two.
const (
	regionTampa = 0 // default agency "HART", tz America/New_York
	regionPuget = 1 // default agency "1", tz America/Los_Angeles
	regionBare  = 2 // never configured: no default agency id, schema-default timezone
)

// adminFixture is the whole wired router -- real migrated SQLite store, real
// auth repository, real login -- with one admin account already logged in.
// These handlers exist to map HTTP onto real repository semantics (window
// validation, ErrNotFound, translation staleness hashes, region 0), so a stub
// store would only test that mapping against a second guess at those
// semantics rather than against the semantics themselves.
type adminFixture struct {
	handler http.Handler
	store   *sqlite.Store
	cookie  *http.Cookie
	// deps is the exact Deps the router was built from, so a test can walk
	// adminRoutes(f.deps) and know it is looking at the same table this
	// fixture's handler serves.
	deps Deps
	// waker records the dispatcher pokes the alert push routes send.
	waker *recordingWaker
}

func newAdminFixture(t *testing.T) *adminFixture {
	t.Helper()
	return newAdminFixtureWith(t, false, nil)
}

// newAdminFixtureWithDeps is newAdminFixture with a hook that adjusts Deps
// just before the router is built. It exists for the tests that need a
// deliberately partial wiring -- an alert push repository with no transport,
// say -- and still want a real store and a real logged-in session.
func newAdminFixtureWithDeps(t *testing.T, mutate func(*Deps)) *adminFixture {
	t.Helper()
	return newAdminFixtureWith(t, false, mutate)
}

// newFullAdminFixture additionally wires the repositories the surveys, ghost
// bus, and alarm route families are gated on (design spec section 5.7), so
// those routes are actually registered. It is separate from newAdminFixture
// so the default fixture keeps proving that an unwired family registers NO
// routes at all.
func newFullAdminFixture(t *testing.T) *adminFixture {
	t.Helper()
	return newAdminFixtureWith(t, true, nil)
}

// newAdminFixtureWith is the shared body of the three constructors above.
// full and mutate are separate parameters, not one folded into the other,
// because mutate runs on the already-built Deps literal and has no handle on
// the store: it can flip a field to nil but it cannot wire a real
// repository, which is exactly what "full" needs to do.
func newAdminFixtureWith(t *testing.T, full bool, mutate func(*Deps)) *adminFixture {
	t.Helper()

	store := sqlitetest.Open(t)
	ctx := context.Background()

	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{
		{ID: regionTampa, Name: "Tampa Bay", OBABaseURL: "https://tampa.example/", SidecarBaseURL: "https://sidecar.example/tampa", Language: "en", Active: true},
		{ID: regionPuget, Name: "Puget Sound", OBABaseURL: "https://puget.example/", SidecarBaseURL: "https://sidecar.example/puget", Language: "en", Active: true},
		{ID: regionBare, Name: "Unconfigured", OBABaseURL: "https://bare.example/", Language: "en", Active: false},
	}, testNow); err != nil {
		t.Fatalf("seed regions: %v", err)
	}
	if err := store.Regions().SetLocalFields(ctx, regionTampa, regions.LocalFields{
		DefaultAgencyID: "HART", Timezone: "America/New_York",
	}, testNow); err != nil {
		t.Fatalf("configure region %d: %v", regionTampa, err)
	}
	if err := store.Regions().SetLocalFields(ctx, regionPuget, regions.LocalFields{
		DefaultAgencyID: "1", Timezone: "America/Los_Angeles",
	}, testNow); err != nil {
		t.Fatalf("configure region %d: %v", regionPuget, err)
	}

	if _, err := store.Auth().CreateUser(ctx, "admin", testHash(), testNow); err != nil {
		t.Fatalf("create admin user: %v", err)
	}

	f := &adminFixture{store: store, waker: &recordingWaker{}}
	deps := Deps{
		Alerts:         store.Alerts(),
		Regions:        store.Regions(),
		Auth:           store.Auth(),
		APIKeys:        store.APIKeys(),
		Now:            func() time.Time { return testNow },
		Logger:         discardLogger(),
		Sleep:          func(time.Duration) {},
		PushRegs:       store.PushRegs(),
		AlertPushes:    store.AlertPushes(),
		AlertPushWaker: f.waker,
	}
	if full {
		deps.Surveys = store.Surveys()
		deps.GhostBus = store.GhostBus()
		deps.Alarms = store.Alarms()
		deps.LiveActivities = store.LiveActivities()
		deps.Deliveries = store.Deliveries()
		deps.Gateway = store.Gateway()
		// Alarm creation resolves a departure through OBA; a stub that
		// always fails degrades every alarm to the generic message, which is
		// the documented fallback and keeps these tests off the network.
		deps.OBA = &fakeOBA{}
	}
	if mutate != nil {
		mutate(&deps)
	}
	f.deps = deps
	f.handler = NewRouter(deps)
	f.cookie = adminLogin(t, f.handler)
	return f
}

// adminLogin goes through the real login endpoint, so every request below
// carries a cookie the real session layer issued.
func adminLogin(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	rec := sendTo(h, http.MethodPost, "/api/admin/v1/session", credentials("admin", testPassword), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	return responseSessionCookie(t, rec)
}

// sendTo issues a request with the given cookie (nil means unauthenticated).
// The headers are what a same-origin fetch from the SPA looks like, so the
// cross-site guard passes.
func sendTo(h http.Handler, method, target, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, target, r)
	req.Host = "sidecar.test"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// do issues an authenticated request.
func (f *adminFixture) do(method, target, body string) *httptest.ResponseRecorder {
	return sendTo(f.handler, method, target, body, f.cookie)
}

// object decodes a JSON object response, failing the test on a wrong status.
func object(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) map[string]any {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode object: %v; body = %s", err, rec.Body.String())
	}
	return m
}

// array decodes a JSON array response, failing the test on a wrong status.
func array(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) []map[string]any {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
	}
	var got []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode array: %v; body = %s", err, rec.Body.String())
	}
	return got
}

// errorText returns the {"error": ...} message of a response.
func errorText(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) string {
	t.Helper()
	return str(t, object(t, rec, wantStatus), "error")
}

// assertContains checks every fragment the caller expects in a message.
func assertContains(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("%s = %q, want it to contain %q", what, got, want)
		}
	}
}

// createAlert posts an alert to one region and returns its decoded body,
// failing on non-201. The region is a path segment now, so it is an argument
// rather than a field in the body.
func (f *adminFixture) createAlert(t *testing.T, regionID int64, body string) map[string]any {
	t.Helper()
	target := fmt.Sprintf("/api/admin/v1/regions/%d/alerts", regionID)
	return object(t, f.do(http.MethodPost, target, body), http.StatusCreated)
}

// createAlertIn posts an alert to one region and returns its id. It replaces
// createAlertID, whose target path had no region in it.
func (f *adminFixture) createAlertIn(t *testing.T, regionID int64, body string) int64 {
	t.Helper()
	return jsonID(t, f.createAlert(t, regionID, body))
}

// stringSet turns a JSON array of strings into a set, so a features
// assertion does not depend on the order the server happened to build it in.
func stringSet(t *testing.T, v any) map[string]bool {
	t.Helper()
	raw, ok := v.([]any)
	if !ok {
		t.Fatalf("expected a JSON array, got %#v", v)
	}
	out := make(map[string]bool, len(raw))
	for _, item := range raw {
		str, isString := item.(string)
		if !isString {
			t.Fatalf("expected a string in the array, got %#v", item)
		}
		out[str] = true
	}
	return out
}

// countAlerts is the "nothing was written" check the rejection tests use.
func (f *adminFixture) countAlerts(t *testing.T) int {
	t.Helper()
	list, err := f.store.Alerts().List(context.Background(), alerts.ListFilter{})
	if err != nil {
		t.Fatalf("count alerts: %v", err)
	}
	return len(list)
}

// storedAlert reads an alert straight out of the store, for the assertions
// that must not go back through the API being tested.
func (f *adminFixture) storedAlert(t *testing.T, id int64) alerts.Alert {
	t.Helper()
	a, err := f.store.Alerts().Get(context.Background(), id)
	if err != nil {
		t.Fatalf("stored alert %d: %v", id, err)
	}
	return a
}

// jsonID reads the "id" field out of any decoded response body. It is
// deliberately not named for one resource: alerts and alert pushes both
// answer with an id, and a helper named for the wrong one reads as a bug at
// the call site.
func jsonID(t *testing.T, m map[string]any) int64 {
	t.Helper()
	v, ok := m["id"].(float64)
	if !ok {
		t.Fatalf("id = %v (%T), want a number", m["id"], m["id"])
	}
	return int64(v)
}

// str reads a string field, failing if it is absent or the wrong type.
func str(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, ok := m[key].(string)
	if !ok {
		t.Fatalf("%s = %v (%T), want a string", key, m[key], m[key])
	}
	return v
}

// num reads a JSON number field, failing if it is absent or the wrong type.
// JSON numbers decode as float64, so every count assertion goes through this
// rather than repeating the type switch inline.
func num(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("%s = %v (%T), want a number", key, m[key], m[key])
	}
	return v
}

func boolean(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	v, ok := m[key].(bool)
	if !ok {
		t.Fatalf("%s = %v (%T), want a bool", key, m[key], m[key])
	}
	return v
}

// assertKeys pins an object's exact field names. The SPA (tasks 10-11) is
// written against these; a rename is a silent break of a client this repo does
// not compile.
func assertKeys(t *testing.T, what string, m map[string]any, want []string) {
	t.Helper()
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	sorted := append([]string(nil), want...)
	sort.Strings(sorted)
	if strings.Join(got, ",") != strings.Join(sorted, ",") {
		t.Errorf("%s fields = %v, want exactly %v", what, got, sorted)
	}
}

var (
	alertJSONFields = []string{
		"id", "region_id", "agency_id", "header", "description", "url",
		"cause", "effect", "severity", "start_time", "end_time",
		"published", "is_test", "created_at", "updated_at", "translations",
	}
	translationJSONFields = []string{"language", "header", "description", "stale", "status", "translated_at"}
)

// translationsOf returns the translations array of a decoded alert.
func translationsOf(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	raw, ok := m["translations"].([]any)
	if !ok {
		t.Fatalf("translations = %v (%T), want an array", m["translations"], m["translations"])
	}
	out := make([]map[string]any, len(raw))
	for i, v := range raw {
		obj, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("translations[%d] = %v (%T), want an object", i, v, v)
		}
		out[i] = obj
	}
	return out
}

// minimalAlertBody is the smallest valid create body for a region that has a
// default agency id. It carries no region_id: the create body no longer
// accepts one, because the region comes from the path.
func minimalAlertBody(header string) string {
	return fmt.Sprintf(`{"header":%q,"start_time":"2026-08-15T14:00:00-07:00"}`, header)
}

// alertPath builds the region-scoped path of one alert, plus an optional
// suffix ("/publish", "/translations/es", ...).
func alertPath(regionID, id int64, suffix string) string {
	return fmt.Sprintf("/api/admin/v1/regions/%d/alerts/%d%s", regionID, id, suffix)
}

// ---------------------------------------------------------------------------
// route wiring
// ---------------------------------------------------------------------------

// TestAdminRoutes_EveryRouteRequiresAPrincipal is the assurance that no admin
// route can reach a handler without its middleware. http.ServeMux cannot be
// enumerated, so registerAdminRoutes registers from a table and this test
// walks the same table: a route added tomorrow is covered the moment it
// exists. The table declares which routes are deliberately principal-free
// (login and logout, for documented reasons); every other one is proven to
// answer 401 unauthenticated through the fully wired router, so a route
// registered without requirePrincipal fails here rather than shipping open.
func TestAdminRoutes_EveryRouteRequiresAPrincipal(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)

	// The only two routes allowed to skip requirePrincipal, and why: login
	// has no session yet, and logout must stay idempotent for a SPA tidying
	// up after a 401 (design spec §4.4/§4.5). The set is pinned rather than
	// derived so a third route cannot quietly join it.
	principalFree := map[string]bool{
		"POST /api/admin/v1/session":   true,
		"DELETE /api/admin/v1/session": true,
	}

	// f.deps, not a zero Deps: some routes are conditional on a dependency
	// being wired (the alert push routes need a repository and a transport),
	// and enumerating a bare Deps would walk right past them -- a conditional
	// route registered without requirePrincipal would ship open with every
	// test in this file still green.
	routes := adminRoutes(f.deps)
	if want := 51; len(routes) != want {
		t.Errorf("admin route table has %d routes, want %d (3 session + 10 alerts + 3 regions + 5 pushes + 3 api_keys + 10 surveys + 3 responses + 4 ghost bus reports + 3 alarms + 2 push registrations + 1 live activities + 3 push deliveries + 1 gateway)",
			len(routes), want)
	}

	seen := map[string]bool{}
	for _, rt := range routes {
		if seen[rt.pattern] {
			t.Errorf("route %q registered twice", rt.pattern)
		}
		seen[rt.pattern] = true

		wantPrincipal := !principalFree[rt.pattern]
		if (rt.allowed != nil) != wantPrincipal {
			t.Errorf("route %q: allowed = %v, want a principal requirement = %v",
				rt.pattern, rt.allowed, wantPrincipal)
		}
		if !wantPrincipal {
			continue
		}

		method, target := concreteRoute(t, rt.pattern)
		rec := sendTo(f.handler, method, target, "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthenticated: status = %d, want 401; body = %s",
				method, target, rec.Code, rec.Body.String())
			continue
		}
		if got := bodyText(rec); got != unauthorizedBody {
			t.Errorf("%s %s unauthenticated: body = %q, want %q", method, target, got, unauthorizedBody)
		}
	}

	for pattern := range principalFree {
		if !seen[pattern] {
			t.Errorf("route table lost %q", pattern)
		}
	}
}

// TestAdminRoutes_PrincipalAllowLists walks the table with each kind of
// credential and asserts each route answers 403 exactly when the kind is not
// in its allowed set. A route that quietly widened its allow-list -- letting
// a region key send a push, say -- fails here rather than in production.
func TestAdminRoutes_PrincipalAllowLists(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	regionKey := f.mintRegionKey(t, regionPuget)
	servicePrincipal := f.mintPrincipal(t)

	pushKey := f.mintRegionKeyWithScopes(t, regionPuget, apikey.Scopes{apikey.ScopePush})

	kinds := []struct {
		name    string
		header  string
		allowed func(principalSet) bool
	}{
		{"region key", "Bearer " + regionKey, func(s principalSet) bool { return s.has(principalRegionKey) }},
		{"service principal", "Bearer " + servicePrincipal, func(s principalSet) bool { return s.has(principalService) }},
		// A push-scoped key is still a region key: it reaches everything an
		// unscoped key reaches, plus the routes that name principalPushKey.
		{"push-scoped region key", "Bearer " + pushKey, func(s principalSet) bool {
			return s.has(principalRegionKey) || s.has(principalPushKey)
		}},
	}

	for _, rt := range adminRoutes(f.deps) {
		if rt.allowed == nil {
			continue // login and logout
		}
		method, target := concreteRoute(t, rt.pattern)
		for _, k := range kinds {
			rec := sendBearer(f.handler, method, target, "", k.header)
			forbidden := rec.Code == http.StatusForbidden && bodyText(rec) == `{"error":"forbidden"}`
			if allowed := k.allowed(rt.allowed); allowed == forbidden {
				t.Errorf("%s %s with %s: status = %d body = %s; allowed = %v",
					method, target, k.name, rec.Code, rec.Body.String(), allowed)
			}
		}
	}
}

// TestRouteTable_PushScopeIsExactlyTheTwoPushWrites pins WHICH routes take
// the push scope and which stay operator-only, derived from the URL pattern
// rather than from the allow-list being checked (TestAdminRoutes_
// PrincipalAllowLists compares the live table against behaviour the same
// table drives, so it is self-consistent and cannot catch a widened
// allow-list on its own).
//
// Send and cancel admit an operator or a region key carrying the push scope
// -- and NOT an unscoped region key, whose blast radius must stay "one
// region's tenant data" (keys design spec section 2.1 as amended by the
// migration design spec section 0.2). No other route may take the push
// scope: "those two routes and only those".
func TestRouteTable_PushScopeIsExactlyTheTwoPushWrites(t *testing.T) {
	t.Parallel()

	pushScoped := map[string]bool{
		"POST /api/admin/v1/regions/{regionId}/alerts/{id}/pushes":            true,
		"DELETE /api/admin/v1/regions/{regionId}/alerts/{id}/pushes/{pushId}": true,
	}
	operatorOnlyPatterns := map[string]bool{
		"GET /api/admin/v1/regions": true,
	}

	f := newFullAdminFixture(t)
	seen := map[string]bool{}
	for _, rt := range adminRoutes(f.deps) {
		switch {
		case pushScoped[rt.pattern]:
			seen[rt.pattern] = true
			assertPushWriteRoute(t, rt)
		case operatorOnlyPatterns[rt.pattern]:
			seen[rt.pattern] = true
			assertOperatorOnlyRoute(t, rt)
		default:
			if rt.allowed.has(principalPushKey) {
				t.Errorf("route %q takes the push scope; only the two push writes may", rt.pattern)
			}
		}
	}
	assertRoutesStillInTable(t, seen, pushScoped)
	assertRoutesStillInTable(t, seen, operatorOnlyPatterns)
}

// assertPushWriteRoute holds one of the two push writes to its allow-list:
// an operator or a push-scoped region key, and nobody else.
func assertPushWriteRoute(t *testing.T, rt adminRoute) {
	t.Helper()
	if rt.allowed.has(principalRegionKey) {
		t.Errorf("route %q admits an unscoped region key", rt.pattern)
	}
	if !rt.allowed.has(principalPushKey) {
		t.Errorf("route %q does not admit a push-scoped key; OBACloud cannot send", rt.pattern)
	}
	if !rt.allowed.has(principalOperator) {
		t.Errorf("route %q does not admit an operator", rt.pattern)
	}
	if rt.allowed.has(principalService) {
		t.Errorf("route %q admits a service principal; it reads no tenant data", rt.pattern)
	}
}

// assertOperatorOnlyRoute holds a route the spec reserves for operators to
// exactly that: no region key of either kind, no service principal.
func assertOperatorOnlyRoute(t *testing.T, rt adminRoute) {
	t.Helper()
	if rt.allowed.has(principalRegionKey) || rt.allowed.has(principalPushKey) || rt.allowed.has(principalService) {
		t.Errorf("route %q admits a non-operator; the spec makes it operator-only", rt.pattern)
	}
}

// assertRoutesStillInTable fails for any pattern the sweep never walked: a
// renamed or dropped route would otherwise silently stop being guarded.
func assertRoutesStillInTable(t *testing.T, seen, want map[string]bool) {
	t.Helper()
	for pattern := range want {
		if !seen[pattern] {
			t.Errorf("route %q is no longer in the table; this test has stopped guarding it", pattern)
		}
	}
}

// TestAdminRoutes_EveryWriteIsCrossSiteGuarded: the guard covers every route,
// not just the session ones, so a browser-marked cross-site write is refused
// before the handler runs even with a valid cookie (design spec §4.4).
func TestAdminRoutes_EveryWriteIsCrossSiteGuarded(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)

	// f.deps for the same reason as the sweep above: the conditional routes
	// have to be in the table being walked or the guard is never checked on
	// them.
	for _, rt := range adminRoutes(f.deps) {
		method, target := concreteRoute(t, rt.pattern)
		if method == http.MethodGet || method == http.MethodHead {
			continue // the guard deliberately ignores safe methods
		}
		req := httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader("{}"))
		req.Host = "sidecar.test"
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(f.cookie)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s cross-site: status = %d, want 403; body = %s",
				method, target, rec.Code, rec.Body.String())
			continue
		}
		if got := bodyText(rec); got != crossSiteBody {
			t.Errorf("%s %s cross-site: body = %q, want %q", method, target, got, crossSiteBody)
		}
	}
}

// concreteRoute turns a ServeMux pattern into a method and a concrete path a
// request can actually be sent to.
func concreteRoute(t *testing.T, pattern string) (method, target string) {
	t.Helper()
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		t.Fatalf("route pattern %q has no method", pattern)
	}
	path = strings.ReplaceAll(path, "{regionId}", "1")
	path = strings.ReplaceAll(path, "{id}", "1")
	path = strings.ReplaceAll(path, "{lang}", "es")
	path = strings.ReplaceAll(path, "{pushId}", "1")
	path = strings.ReplaceAll(path, "{keyId}", "1")
	path = strings.ReplaceAll(path, "{publicId}", "p")
	if strings.ContainsAny(path, "{}") {
		t.Fatalf("route pattern %q has a wildcard this test does not know how to fill", pattern)
	}
	return method, path
}

// ---------------------------------------------------------------------------
// POST /alerts
// ---------------------------------------------------------------------------

// TestAdminAlerts_CreateSuccess pins the whole 201 contract, including the
// exact field names tasks 10-11 build against.
func TestAdminAlerts_CreateSuccess(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/alerts", `{
		"agency_id": "explicit-agency",
		"header": "Route 44 detoured",
		"description": "Use 11th Ave",
		"url": "https://example.org/44",
		"cause": "construction",
		"effect": "DETOUR",
		"severity": "WARNING",
		"start_time": "2026-08-15T14:00:00-07:00",
		"end_time": "2026-08-16T14:00:00-07:00",
		"is_test": true
	}`)
	got := object(t, rec, http.StatusCreated)
	assertKeys(t, "alert", got, alertJSONFields)

	id := jsonID(t, got)
	if want := alertPath(regionPuget, id, ""); rec.Header().Get("Location") != want {
		t.Errorf("Location = %q, want %q", rec.Header().Get("Location"), want)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	if got["region_id"] != float64(regionPuget) {
		t.Errorf("region_id = %v, want %d", got["region_id"], regionPuget)
	}
	// The explicit agency id must win over the region default ("1"). Nothing
	// else in the response distinguishes the two.
	if v := str(t, got, "agency_id"); v != "explicit-agency" {
		t.Errorf("agency_id = %q, want %q (the explicit value, not the region default)", v, "explicit-agency")
	}
	if v := str(t, got, "header"); v != "Route 44 detoured" {
		t.Errorf("header = %q", v)
	}
	if v := str(t, got, "description"); v != "Use 11th Ave" {
		t.Errorf("description = %q", v)
	}
	if v := str(t, got, "url"); v != "https://example.org/44" {
		t.Errorf("url = %q", v)
	}
	if v := str(t, got, "cause"); v != "CONSTRUCTION" {
		t.Errorf("cause = %q, want CONSTRUCTION (ParseCause normalizes case)", v)
	}
	if v := str(t, got, "effect"); v != "DETOUR" {
		t.Errorf("effect = %q", v)
	}
	if v := str(t, got, "severity"); v != "WARNING" {
		t.Errorf("severity = %q", v)
	}
	// Responses are RFC 3339 UTC regardless of the offset the author sent.
	if v := str(t, got, "start_time"); v != "2026-08-15T21:00:00Z" {
		t.Errorf("start_time = %q, want 2026-08-15T21:00:00Z", v)
	}
	if v := str(t, got, "end_time"); v != "2026-08-16T21:00:00Z" {
		t.Errorf("end_time = %q, want 2026-08-16T21:00:00Z", v)
	}
	if boolean(t, got, "published") {
		t.Error("published = true; a newly created alert is a draft")
	}
	if !boolean(t, got, "is_test") {
		t.Error("is_test = false, want true")
	}
	if v := str(t, got, "created_at"); v != testNow.Format(time.RFC3339) {
		t.Errorf("created_at = %q, want %q (the injected clock)", v, testNow.Format(time.RFC3339))
	}
	if v := str(t, got, "updated_at"); v != testNow.Format(time.RFC3339) {
		t.Errorf("updated_at = %q, want %q", v, testNow.Format(time.RFC3339))
	}
	if tr := translationsOf(t, got); len(tr) != 0 {
		t.Errorf("translations = %v, want an empty array", tr)
	}

	stored := f.storedAlert(t, id)
	if stored.AgencyID != "explicit-agency" {
		t.Errorf("stored agency_id = %q, want explicit-agency", stored.AgencyID)
	}
	if want := time.Date(2026, 8, 15, 21, 0, 0, 0, time.UTC); !stored.StartTime.Equal(want) {
		t.Errorf("stored start = %v, want %v", stored.StartTime, want)
	}
}

// TestAdminAlerts_CreateResolvesAgency mirrors the CLI: explicit value, else
// the region default, else a 400 that says how to fix it.
func TestAdminAlerts_CreateResolvesAgency(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)

	t.Run("falls back to the region default", func(t *testing.T) {
		got := f.createAlert(t, regionPuget, minimalAlertBody("region default"))
		if v := str(t, got, "agency_id"); v != "1" {
			t.Errorf("agency_id = %q, want the region default %q", v, "1")
		}
	})

	t.Run("region 0 is a real region", func(t *testing.T) {
		got := f.createAlert(t, regionTampa, minimalAlertBody("tampa"))
		if got["region_id"] != float64(0) {
			t.Errorf("region_id = %v, want 0", got["region_id"])
		}
		if v := str(t, got, "agency_id"); v != "HART" {
			t.Errorf("agency_id = %q, want region 0's default %q", v, "HART")
		}
	})

	t.Run("no explicit value and no region default", func(t *testing.T) {
		rec := f.do(http.MethodPost, "/api/admin/v1/regions/2/alerts", minimalAlertBody("bare"))
		assertContains(t, "error", errorText(t, rec, http.StatusBadRequest),
			"no agency_id given", "region 2", "PATCH /api/admin/v1/regions/2", "agency_id")
	})

	t.Run("blank region default", func(t *testing.T) {
		blank := newAdminFixtureWithDeps(t, func(d *Deps) {
			d.Regions = blankDefaultRegions{d.Regions}
		})
		// Region 1 stores default "1", so this 400 can only come from the wrapper.
		rec := blank.do(http.MethodPost, "/api/admin/v1/regions/1/alerts", minimalAlertBody("blank"))
		assertContains(t, "error", errorText(t, rec, http.StatusBadRequest),
			"no agency_id given", "region 1", "PATCH /api/admin/v1/regions/1", "agency_id")
	})
}

// blankDefaultRegions reports a whitespace-only default agency id for every
// region without storing one.
type blankDefaultRegions struct {
	regions.Repository
}

func (b blankDefaultRegions) Get(ctx context.Context, id int64) (regions.Region, error) {
	r, err := b.Repository.Get(ctx, id)
	r.DefaultAgencyID = " \t"
	return r, err
}

// TestAdminAlerts_CreateRejections covers every 4xx the create path owes the
// SPA, each with the status that tells the client what to do about it, and
// each proving nothing was written.
func TestAdminAlerts_CreateRejections(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)

	tests := []struct {
		name        string
		body        string
		wantStatus  int
		wantInError []string
	}{
		{
			// createAlertRequest.RegionID survives only so it can be
			// refused: the region is the path now, and a stale client that
			// still sends the field must not believe it targeted a region
			// (design spec section 5.1).
			name: "region_id in the body", body: `{"region_id":0,"header":"x","start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"region_id", "path"},
		},
		{
			// Explicitly null is absent, not present: JSON cannot tell them
			// apart on a plain field, and a *int64 can.
			name: "null region_id is accepted", body: `{"region_id":null,"header":"x","start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusCreated,
		},
		{
			name:       "naive start time",
			body:       `{"header":"x","start_time":"2026-08-15T14:00:00"}`,
			wantStatus: http.StatusBadRequest,
			// A naive datetime is never guessed at: the message names the
			// region's configured zone so the author can write the offset.
			wantInError: []string{"RFC 3339", "explicit offset", "region 1", "America/Los_Angeles"},
		},
		{
			name: "naive end time", body: `{"header":"x","start_time":"2026-08-15T14:00:00-07:00","end_time":"2026-08-16T14:00:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"explicit offset"},
		},
		{
			name: "end before start", body: `{"header":"x","start_time":"2026-08-15T14:00:00-07:00","end_time":"2026-08-14T14:00:00-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"must be after start"},
		},
		{
			name: "same-second subsecond interval", body: `{"header":"x","start_time":"2026-08-15T14:00:00.100-07:00","end_time":"2026-08-15T14:00:00.900-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"must be after start", "whole-second precision"},
		},
		{
			name: "start before the epoch guard", body: `{"header":"x","start_time":"1999-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"check the year"},
		},
		{
			name: "unknown cause", body: `{"header":"x","start_time":"2026-08-15T14:00:00-07:00","cause":"NOT_A_CAUSE"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"unknown cause", "CONSTRUCTION"},
		},
		{
			name: "unknown effect", body: `{"header":"x","start_time":"2026-08-15T14:00:00-07:00","effect":"NOT_AN_EFFECT"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"unknown effect", "DETOUR"},
		},
		{
			name: "unknown severity", body: `{"header":"x","start_time":"2026-08-15T14:00:00-07:00","severity":"CATASTROPHIC"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"unknown severity", "WARNING"},
		},
		{
			name: "empty agency id", body: `{"agency_id":"","header":"x","start_time":"2026-08-15T14:00:00-07:00"}`,
			// With a plain `string` field, JSON cannot distinguish an empty
			// agency_id from an absent one, so an empty value falls back to the
			// region default rather than erroring. The CLI *can* tell them
			// apart -- it tracks which flags were visited, so an explicit
			// `--agency-id ""` reaches the "no default agency id" error instead
			// of falling back. This row pins the API's answer, which must
			// never be an empty stored agency_id: that produces a feed entry
			// no OBA app matches.
			wantStatus: http.StatusCreated,
		},
		{
			name: "blank agency id", body: `{"agency_id":" \t","header":"x","start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusCreated,
		},
		{
			name: "malformed JSON", body: `{`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"invalid JSON"},
		},
		{
			name: "empty body", body: ` `,
			wantStatus: http.StatusBadRequest, wantInError: []string{"invalid JSON"},
		},
		{
			// alertRepo.Create also rejects this, but the handler must catch
			// it first: reaching the repository would surface as a bare 500,
			// and riders would never see a header-less alert reach the feed
			// in the first place.
			name: "missing header", body: `{"start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"header"},
		},
		{
			name: "empty header", body: `{"header":"","start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"header"},
		},
		{
			name: "blank header", body: `{"header":" \t","start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"header is required"},
		},
		{
			name: "blank description", body: `{"header":"x","description":" \t","start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusBadRequest, wantInError: []string{"description", "whitespace"},
		},
		{
			name: "empty description", body: `{"header":"x","description":"","start_time":"2026-08-15T14:00:00-07:00"}`,
			wantStatus: http.StatusCreated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := f.countAlerts(t)
			rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/alerts", tt.body)

			if tt.wantStatus == http.StatusCreated {
				got := object(t, rec, http.StatusCreated)
				if v := str(t, got, "agency_id"); v != "1" {
					t.Errorf("agency_id = %q, want the region default %q", v, "1")
				}
				return
			}

			assertContains(t, "error", errorText(t, rec, tt.wantStatus), tt.wantInError...)
			if after := f.countAlerts(t); after != before {
				t.Errorf("rejected create wrote %d alert(s)", after-before)
			}
		})
	}
}

// TestAdminAlerts_CreateEmptyEnumsDegrade: the enum fields are optional, and
// ParseX already turns "" into the UNKNOWN_* fallback.
func TestAdminAlerts_CreateEmptyEnumsDegrade(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	got := f.createAlert(t, regionPuget, minimalAlertBody("no enums"))
	if v := str(t, got, "cause"); v != "UNKNOWN_CAUSE" {
		t.Errorf("cause = %q, want UNKNOWN_CAUSE", v)
	}
	if v := str(t, got, "effect"); v != "UNKNOWN_EFFECT" {
		t.Errorf("effect = %q, want UNKNOWN_EFFECT", v)
	}
	if v := str(t, got, "severity"); v != "UNKNOWN_SEVERITY" {
		t.Errorf("severity = %q, want UNKNOWN_SEVERITY", v)
	}
	if _, ok := got["end_time"]; !ok {
		t.Error("end_time is absent; it must be present and null so the SPA can read it unconditionally")
	}
	if got["end_time"] != nil {
		t.Errorf("end_time = %v, want null for an open-ended alert", got["end_time"])
	}
}

// ---------------------------------------------------------------------------
// GET /alerts
// ---------------------------------------------------------------------------

// TestAdminAlerts_List covers the listing semantics. The region is no longer a
// filter that can be omitted or spelled wrong -- it is the collection's own
// scope -- so what is left to get subtly wrong is that region 0 is a real
// region and that an empty result is an array.
func TestAdminAlerts_List(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	tampa := f.createAlertIn(t, regionTampa, minimalAlertBody("tampa alert"))
	puget := f.createAlertIn(t, regionPuget, minimalAlertBody("puget alert"))

	idsOf := func(t *testing.T, rec *httptest.ResponseRecorder) []int64 {
		t.Helper()
		var out []int64
		for _, m := range array(t, rec, http.StatusOK) {
			out = append(out, jsonID(t, m))
		}
		sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
		return out
	}
	equal := func(a, b []int64) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}

	t.Run("region 0 is a real region, not unset", func(t *testing.T) {
		got := idsOf(t, f.do(http.MethodGet, "/api/admin/v1/regions/0/alerts", ""))
		if want := []int64{tampa}; !equal(got, want) {
			t.Errorf("ids = %v, want %v", got, want)
		}
	})

	t.Run("each region sees only its own", func(t *testing.T) {
		got := idsOf(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts", ""))
		if want := []int64{puget}; !equal(got, want) {
			t.Errorf("ids = %v, want %v", got, want)
		}
	})

	t.Run("a region with no alerts is an empty array, not null", func(t *testing.T) {
		rec := f.do(http.MethodGet, "/api/admin/v1/regions/2/alerts", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		// Literally "[]": a nil slice marshals to null, which every caller in
		// the SPA would then have to special-case.
		if body := bodyText(rec); body != "[]" {
			t.Errorf("body = %q, want %q", body, "[]")
		}
	})

	t.Run("list items carry the full alert shape", func(t *testing.T) {
		items := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts", ""), http.StatusOK)
		if len(items) != 1 {
			t.Fatalf("items = %d, want 1", len(items))
		}
		assertKeys(t, "listed alert", items[0], alertJSONFields)
	})

	t.Run("drafts are included; this is the authoring view", func(t *testing.T) {
		items := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts", ""), http.StatusOK)
		if len(items) == 0 {
			t.Fatal("the authoring list dropped every draft")
		}
		for _, m := range items {
			if boolean(t, m, "published") {
				t.Errorf("alert %d is published; the fixture only created drafts", jsonID(t, m))
			}
		}
	})
}

func TestAdminAlerts_ListFilters(t *testing.T) {
	t.Parallel()
	f := newAdminFixture(t)
	wanted := f.createAlertIn(t, regionPuget, `{
		"header":"Weekend closure", "description":"Detour via Pine Street",
		"start_time":"2026-08-15T14:00:00-07:00"
	}`)
	test := f.createAlertIn(t, regionPuget, `{
		"header":"Pine street test", "is_test":true, "start_time":"2026-08-15T14:00:00-07:00"
	}`)
	f.createAlertIn(t, regionPuget, minimalAlertBody("Pine Street draft"))
	other := f.createAlertIn(t, regionTampa, minimalAlertBody("Pine Street in another region"))
	unrelated := f.createAlertIn(t, regionPuget, minimalAlertBody("Station elevator closure"))
	for _, x := range []struct{ region, id int64 }{
		{regionPuget, wanted}, {regionPuget, test}, {regionPuget, unrelated}, {regionTampa, other},
	} {
		object(t, f.do(http.MethodPost, alertPath(x.region, x.id, "/publish"), ""), http.StatusOK)
	}
	object(t, f.do(http.MethodPut, alertPath(regionPuget, wanted, "/translations/es"),
		`{"header":"Cierre de fin de semana"}`), http.StatusOK)

	path := "/api/admin/v1/regions/1/alerts"
	response := f.do(http.MethodGet, path+"?q=PINE+STREET&status=published&test=false&include=translations", "")
	items := array(t, response, http.StatusOK)
	if len(items) != 1 || jsonID(t, items[0]) != wanted {
		t.Fatalf("filtered alerts = %v, want only %d", items, wanted)
	}
	if len(translationsOf(t, items[0])) != 1 {
		t.Errorf("alert %d lost its translation", wanted)
	}
	for _, query := range []string{"status=unknown", "test=unknown"} {
		if rec := f.do(http.MethodGet, path+"?"+query, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", query, rec.Code)
		}
	}
}

// ---------------------------------------------------------------------------
// GET /alerts/{id}
// ---------------------------------------------------------------------------

func TestAdminAlerts_Get(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, minimalAlertBody("fetch me"))

	t.Run("found", func(t *testing.T) {
		got := object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)
		assertKeys(t, "alert", got, alertJSONFields)
		if jsonID(t, got) != id {
			t.Errorf("id = %v, want %d", got["id"], id)
		}
		if v := str(t, got, "header"); v != "fetch me" {
			t.Errorf("header = %q, want %q", v, "fetch me")
		}
	})

	t.Run("unknown id is a 404", func(t *testing.T) {
		rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts/99999", "")
		assertContains(t, "error", errorText(t, rec, http.StatusNotFound), "not found")
	})

	t.Run("non-integer id is a 400", func(t *testing.T) {
		rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts/abc", "")
		assertContains(t, "error", errorText(t, rec, http.StatusBadRequest), "id")
	})
}

// ---------------------------------------------------------------------------
// PATCH /alerts/{id}
// ---------------------------------------------------------------------------

// TestAdminAlerts_PatchAppliesOnlyWhatWasSent is the pointer-field contract:
// an absent field leaves the stored value alone.
func TestAdminAlerts_DraftFeedPreviewMatchesPublication(t *testing.T) {
	t.Parallel()
	f := newAdminFixture(t)
	start := testNow.Add(time.Hour)
	id := f.createAlertIn(t, regionPuget, fmt.Sprintf(`{
		"header":"Old header", "description":"Use Pine Street", "agency_id":"KCM", "start_time":%q
	}`, start.Format(time.RFC3339)))
	path := alertPath(regionPuget, id, "")
	object(t, f.do(http.MethodPut, path+"/translations/es",
		`{"header":"Texto anterior","description":"Usa Pine Street"}`), http.StatusOK)
	object(t, f.do(http.MethodPatch, path, `{"header":"Bridge closure"}`), http.StatusOK)

	previewResponse := f.do(http.MethodGet, path+"?include=feed_preview", "")
	var preview struct {
		Feed json.RawMessage `json:"feed_preview"`
	}
	if err := json.Unmarshal(previewResponse.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if len(preview.Feed) == 0 {
		t.Fatalf("GET draft feed preview returned %d without a feed: %s", previewResponse.Code, previewResponse.Body.String())
	}
	if got := previewResponse.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("draft Cache-Control = %q, want no-store", got)
	}
	var staged gtfs.FeedMessage
	if err := protojson.Unmarshal(preview.Feed, &staged); err != nil {
		t.Fatalf("invalid feed preview: %v", err)
	}
	if len(staged.Entity) != 1 {
		t.Fatalf("preview entities = %v, want one", staged.Entity)
	}
	rendered := staged.Entity[0].GetAlert()
	periods := rendered.GetActivePeriod()
	if len(periods) != 1 || periods[0].GetEnd() != uint64(start.Add(alerts.DefaultDuration).Unix()) {
		t.Errorf("preview active periods = %v, want the feed's default duration", periods)
	}
	if got := rendered.GetHeaderText().GetTranslation(); len(got) != 1 || got[0].GetText() != "Bridge closure" {
		t.Errorf("preview header contains incorrect or stale text: %v", got)
	}
	if got := rendered.GetDescriptionText().GetTranslation(); len(got) != 2 {
		t.Errorf("preview description = %v, want English and current Spanish", got)
	}
	regular := object(t, f.do(http.MethodGet, path, ""), http.StatusOK)
	if _, present := regular["feed_preview"]; present {
		t.Errorf("ordinary alert detail included the optional preview")
	}

	const publicPath = "/api/v1/regions/1/alerts.pbtext"
	var before gtfs.FeedMessage
	if err := protojson.Unmarshal(f.do(http.MethodGet, publicPath, "").Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if len(before.Entity) != 0 {
		t.Error("preview made the draft visible in the rider feed")
	}
	object(t, f.do(http.MethodPost, path+"/publish", ""), http.StatusOK)
	var published gtfs.FeedMessage
	if err := protojson.Unmarshal(f.do(http.MethodGet, publicPath, "").Body.Bytes(), &published); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(&staged, &published) {
		t.Errorf("preview differs from published feed: %v vs %v", &staged, &published)
	}
}

func TestAdminAlerts_PatchAppliesOnlyWhatWasSent(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	created := f.createAlert(t, regionPuget, `{
		"agency_id": "before", "header": "before header",
		"description": "before description", "url": "https://before.example",
		"cause": "CONSTRUCTION", "effect": "DETOUR", "severity": "WARNING",
		"start_time": "2026-08-15T14:00:00-07:00", "end_time": "2026-08-20T14:00:00-07:00",
		"is_test": true
	}`)
	id := jsonID(t, created)

	got := object(t, f.do(http.MethodPatch, alertPath(regionPuget, id, ""),
		`{"header":"after header","severity":"SEVERE"}`), http.StatusOK)
	assertKeys(t, "alert", got, alertJSONFields)

	if v := str(t, got, "header"); v != "after header" {
		t.Errorf("header = %q, want %q", v, "after header")
	}
	if v := str(t, got, "severity"); v != "SEVERE" {
		t.Errorf("severity = %q, want SEVERE", v)
	}
	for _, field := range []string{"region_id", "agency_id", "description", "url", "cause", "effect", "start_time", "end_time", "published", "is_test", "created_at"} {
		if got[field] != created[field] {
			t.Errorf("%s = %v, want %v unchanged", field, got[field], created[field])
		}
	}
}

// TestAdminAlerts_PatchEndTime covers the one field JSON cannot express with
// null alone: clear_end_time is a distinct flag, and ignoring it would leave a
// stale end time on an alert an author explicitly reopened.
func TestAdminAlerts_PatchEndTime(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	windowed := `{"header":"windowed","start_time":"2026-08-15T14:00:00-07:00","end_time":"2026-08-20T14:00:00-07:00"}`

	t.Run("clear_end_time reopens the alert", func(t *testing.T) {
		id := f.createAlertIn(t, regionPuget, windowed)
		got := object(t, f.do(http.MethodPatch, alertPath(regionPuget, id, ""), `{"clear_end_time":true}`), http.StatusOK)
		if got["end_time"] != nil {
			t.Errorf("end_time = %v, want null after clear_end_time", got["end_time"])
		}
		if stored := f.storedAlert(t, id); stored.EndTime != nil {
			t.Errorf("stored end time = %v, want nil; clear_end_time was ignored", *stored.EndTime)
		}
	})

	t.Run("end_time replaces the window", func(t *testing.T) {
		id := f.createAlertIn(t, regionPuget, windowed)
		got := object(t, f.do(http.MethodPatch, alertPath(regionPuget, id, ""),
			`{"end_time":"2026-08-25T14:00:00-07:00"}`), http.StatusOK)
		if v := str(t, got, "end_time"); v != "2026-08-25T21:00:00Z" {
			t.Errorf("end_time = %q, want 2026-08-25T21:00:00Z", v)
		}
	})

	t.Run("an absent end_time leaves the window alone", func(t *testing.T) {
		id := f.createAlertIn(t, regionPuget, windowed)
		got := object(t, f.do(http.MethodPatch, alertPath(regionPuget, id, ""), `{"header":"only the header"}`), http.StatusOK)
		if v := str(t, got, "end_time"); v != "2026-08-20T21:00:00Z" {
			t.Errorf("end_time = %q, want the original 2026-08-20T21:00:00Z", v)
		}
	})

	t.Run("end_time and clear_end_time together are a 400", func(t *testing.T) {
		id := f.createAlertIn(t, regionPuget, windowed)
		rec := f.do(http.MethodPatch, alertPath(regionPuget, id, ""),
			`{"end_time":"2026-08-25T14:00:00-07:00","clear_end_time":true}`)
		assertContains(t, "error", errorText(t, rec, http.StatusBadRequest), "end_time", "clear_end_time")
		if stored := f.storedAlert(t, id); stored.EndTime == nil {
			t.Error("a rejected patch cleared the end time anyway")
		}
	})

	t.Run("a new end time is validated against the stored start", func(t *testing.T) {
		id := f.createAlertIn(t, regionPuget, windowed)
		rec := f.do(http.MethodPatch, alertPath(regionPuget, id, ""), `{"end_time":"2026-08-01T14:00:00-07:00"}`)
		assertContains(t, "error", errorText(t, rec, http.StatusBadRequest), "must be after start")
	})

	t.Run("a new start time is validated against the stored end", func(t *testing.T) {
		id := f.createAlertIn(t, regionPuget, windowed)
		rec := f.do(http.MethodPatch, alertPath(regionPuget, id, ""), `{"start_time":"2026-09-01T14:00:00-07:00"}`)
		assertContains(t, "error", errorText(t, rec, http.StatusBadRequest), "must be after start")
	})

	t.Run("clear_end_time rescues a start moved past the old end", func(t *testing.T) {
		// The merged view is what gets validated: clearing the end and moving
		// the start past it in one request is legal, and a handler that
		// validated the new start against the *stored* end would reject it.
		id := f.createAlertIn(t, regionPuget, windowed)
		got := object(t, f.do(http.MethodPatch, alertPath(regionPuget, id, ""),
			`{"start_time":"2026-09-01T14:00:00-07:00","clear_end_time":true}`), http.StatusOK)
		if got["end_time"] != nil {
			t.Errorf("end_time = %v, want null", got["end_time"])
		}
		if v := str(t, got, "start_time"); v != "2026-09-01T21:00:00Z" {
			t.Errorf("start_time = %q, want 2026-09-01T21:00:00Z", v)
		}
	})
}

func TestAdminAlerts_PatchRejections(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, minimalAlertBody("patch target"))
	target := alertPath(regionPuget, id, "")

	tests := []struct {
		name        string
		path        string
		body        string
		wantStatus  int
		wantInError []string
	}{
		{"unknown id", "/api/admin/v1/regions/1/alerts/99999", `{"header":"x"}`, http.StatusNotFound, []string{"not found"}},
		{"non-integer id", "/api/admin/v1/regions/1/alerts/abc", `{"header":"x"}`, http.StatusBadRequest, []string{"id"}},
		{"naive start time", target, `{"start_time":"2026-08-15T14:00:00"}`, http.StatusBadRequest, []string{"explicit offset", "America/Los_Angeles"}},
		{"naive end time", target, `{"end_time":"2026-08-15T14:00:00"}`, http.StatusBadRequest, []string{"explicit offset"}},
		{"empty agency id", target, `{"agency_id":""}`, http.StatusBadRequest, []string{"agency_id"}},
		{"empty header", target, `{"header":""}`, http.StatusBadRequest, []string{"header"}},
		{"blank agency id", target, `{"agency_id":" \t"}`, http.StatusBadRequest, []string{"agency_id must not be empty"}},
		{"blank header", target, `{"header":" \t"}`, http.StatusBadRequest, []string{"header must not be empty"}},
		{"blank description", target, `{"description":" \t"}`, http.StatusBadRequest, []string{"description", "whitespace"}},
		{"unknown cause", target, `{"cause":"NOPE"}`, http.StatusBadRequest, []string{"unknown cause"}},
		{"unknown effect", target, `{"effect":"NOPE"}`, http.StatusBadRequest, []string{"unknown effect"}},
		{"unknown severity", target, `{"severity":"NOPE"}`, http.StatusBadRequest, []string{"unknown severity"}},
		{"malformed JSON", target, `{"header":`, http.StatusBadRequest, []string{"invalid JSON"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertContains(t, "error", errorText(t, f.do(http.MethodPatch, tt.path, tt.body), tt.wantStatus), tt.wantInError...)
		})
	}

	// None of the rejected patches may have touched the row.
	stored := f.storedAlert(t, id)
	if stored.HeaderText != "patch target" || stored.AgencyID != "1" {
		t.Errorf("rejected patches mutated the alert: header = %q, agency = %q", stored.HeaderText, stored.AgencyID)
	}
	if !stored.UpdatedAt.Equal(testNow) {
		t.Errorf("stored updated_at = %v, want %v", stored.UpdatedAt, testNow)
	}
}

// TestAdminAlerts_PatchIsTestFalse: is_test is a *bool precisely so that
// sending false clears the flag instead of reading as "absent". A test alert
// that stays flagged after an author promotes it never reaches riders.
func TestAdminAlerts_PatchIsTestFalse(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, `{"header":"promote me","start_time":"2026-08-15T14:00:00-07:00","is_test":true}`)

	got := object(t, f.do(http.MethodPatch, alertPath(regionPuget, id, ""), `{"is_test":false}`), http.StatusOK)
	if boolean(t, got, "is_test") {
		t.Error("is_test = true, want false")
	}
	if f.storedAlert(t, id).IsTest {
		t.Error("stored is_test = true, want false")
	}
}

// TestAdminAlerts_PatchKeepsTranslations: the PATCH response is the full alert,
// which means the translations have to come back with it -- the repository's
// Update return value carries none, so a handler that skipped the re-read
// would tell the SPA every translation had just been deleted.
func TestAdminAlerts_PatchKeepsTranslations(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, minimalAlertBody("translated"))
	f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), `{"header":"Encabezado"}`)

	got := object(t, f.do(http.MethodPatch, alertPath(regionPuget, id, ""), `{"url":"https://example.org"}`), http.StatusOK)
	if tr := translationsOf(t, got); len(tr) != 1 {
		t.Errorf("translations = %v, want the one es translation", tr)
	}
}

// ---------------------------------------------------------------------------
// publish / unpublish / delete
// ---------------------------------------------------------------------------

func TestAdminAlerts_PublishUnpublish(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, minimalAlertBody("publish me"))

	got := object(t, f.do(http.MethodPost, alertPath(regionPuget, id, "/publish"), ""), http.StatusOK)
	assertKeys(t, "published alert", got, alertJSONFields)
	if !boolean(t, got, "published") {
		t.Error("published = false after POST /publish")
	}
	if !f.storedAlert(t, id).Published {
		t.Error("stored published = false after POST /publish")
	}

	got = object(t, f.do(http.MethodPost, alertPath(regionPuget, id, "/unpublish"), ""), http.StatusOK)
	if boolean(t, got, "published") {
		t.Error("published = true after POST /unpublish")
	}
	if f.storedAlert(t, id).Published {
		t.Error("stored published = true after POST /unpublish")
	}

	for _, suffix := range []string{"/publish", "/unpublish"} {
		rec := f.do(http.MethodPost, "/api/admin/v1/regions/1/alerts/99999"+suffix, "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("POST /regions/1/alerts/99999%s: status = %d, want 404; body = %s", suffix, rec.Code, rec.Body.String())
		}
	}
}

func TestAdminAlerts_CopyAsDraft(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	source := f.createAlertIn(t, regionPuget, `{
		"header":"Weekend closure", "description":"Original description", "agency_id":"KCM",
		"start_time":"2026-08-11T09:00:00Z", "end_time":"2026-08-12T09:00:00Z",
		"cause":"CONSTRUCTION", "effect":"DETOUR", "severity":"WARNING", "is_test":true
	}`)
	object(t, f.do(http.MethodPut, alertPath(regionPuget, source, "/translations/es"),
		`{"header":"Cierre de fin de semana","description":"Texto anterior"}`), http.StatusOK)
	object(t, f.do(http.MethodPatch, alertPath(regionPuget, source, ""),
		`{"description":"Current description"}`), http.StatusOK)
	object(t, f.do(http.MethodPost, alertPath(regionPuget, source, "/publish"), ""), http.StatusOK)

	response := f.do(http.MethodPost, alertPath(regionPuget, source, "/copy"), "")
	body := object(t, response, http.StatusCreated)
	copied := jsonID(t, body)
	if copied == source || response.Header().Get("Location") != alertPath(regionPuget, copied, "") {
		t.Fatalf("copy ID = %d, Location = %q, source ID = %d", copied, response.Header().Get("Location"), source)
	}
	got := f.storedAlert(t, copied)
	if got.Published || !got.IsTest || !got.StartTime.Equal(f.deps.Now()) || got.EndTime != nil {
		t.Fatalf("copy does not have a fresh draft schedule: %+v", got)
	}
	if got.HeaderText != "Weekend closure" || got.DescriptionText != "Current description" || got.AgencyID != "KCM" ||
		got.Cause != "CONSTRUCTION" || got.Effect != "DETOUR" || got.Severity != "WARNING" {
		t.Errorf("copy lost alert content: %+v", got)
	}
	copies := got.Translations
	if len(copies) != 1 || copies[0].Language != "es" || copies[0].Field != alerts.FieldHeader ||
		copies[0].Text != "Cierre de fin de semana" || got.TranslationStale(copies[0]) {
		t.Errorf("copy translations = %+v, want just the fresh Spanish header", copies)
	}
	if original := f.storedAlert(t, source); !original.Published || original.EndTime == nil || len(original.Translations) != 2 {
		t.Errorf("source changed when copied: %+v", original)
	}
	if f.waker.calls != 0 {
		t.Errorf("copy scheduled a push")
	}
}

func TestAdminAlerts_Delete(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, minimalAlertBody("delete me"))
	target := alertPath(regionPuget, id, "")

	rec := f.do(http.MethodDelete, target, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 body = %q, want empty", rec.Body.String())
	}

	if after := f.do(http.MethodGet, target, ""); after.Code != http.StatusNotFound {
		t.Errorf("GET after delete: status = %d, want 404", after.Code)
	}
	if again := f.do(http.MethodDelete, target, ""); again.Code != http.StatusNotFound {
		t.Errorf("second delete: status = %d, want 404", again.Code)
	}
}

// ---------------------------------------------------------------------------
// translations
// ---------------------------------------------------------------------------

// TestAdminAlerts_ListIncludeTranslations: ?include=translations fills each
// listed alert's translations in exactly the GET /alerts/{id} shape, in one
// request; without it the array stays empty, as before; an unknown include
// is a 400 rather than silently ignored.
func TestAdminAlerts_ListIncludeTranslations(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	translated := f.createAlertIn(t, regionPuget, minimalAlertBody("one"))
	bare := f.createAlertIn(t, regionPuget, minimalAlertBody("two"))
	foreign := f.createAlertIn(t, regionTampa, minimalAlertBody("tampa"))
	object(t, f.do(http.MethodPut, alertPath(regionPuget, translated, "/translations/es"),
		`{"header":"Uno","status":"machine","translated_at":"2026-08-11T11:00:00Z"}`), http.StatusOK)
	object(t, f.do(http.MethodPut, alertPath(regionPuget, translated, "/translations/fr"), `{"header":"Un"}`), http.StatusOK)
	object(t, f.do(http.MethodPut, alertPath(regionTampa, foreign, "/translations/es"), `{"header":"Tampa"}`), http.StatusOK)

	for _, item := range array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts", ""), http.StatusOK) {
		if tr := translationsOf(t, item); len(tr) != 0 {
			t.Errorf("default list: alert %d carries %d translations, want none", jsonID(t, item), len(tr))
		}
	}

	items := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts?include=translations", ""), http.StatusOK)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	for _, item := range items {
		id := jsonID(t, item)
		single := object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)
		got, _ := json.Marshal(item["translations"])
		want, _ := json.Marshal(single["translations"])
		if string(got) != string(want) {
			t.Errorf("alert %d: listed translations %s, GET shows %s", id, got, want)
		}
		switch id {
		case translated:
			if len(translationsOf(t, item)) != 2 {
				t.Errorf("alert %d: translations = %s, want es and fr", id, got)
			}
		case bare:
			if len(translationsOf(t, item)) != 0 {
				t.Errorf("alert %d: translations = %s, want none", id, got)
			}
		}
	}

	if rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts?include=everything", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown include: status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

// TestAdminAlerts_TranslationProvenance: PUT stores status (machine |
// edited, default edited) and translated_at (default now); GET reports both
// per language; a row written before provenance existed reads null for
// both, so OBACloud can say "unknown" rather than guess.
func TestAdminAlerts_TranslationProvenance(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, `{"header":"English header","description":"English description","start_time":"2026-08-15T14:00:00-07:00"}`)
	language := func(got map[string]any, lang string) map[string]any {
		t.Helper()
		for _, tr := range translationsOf(t, got) {
			if tr["language"] == lang {
				return tr
			}
		}
		t.Fatalf("no %s translation in %v", lang, got["translations"])
		return nil
	}

	machine := object(t, f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"),
		`{"header":"Encabezado","description":"Detalle","status":"machine","translated_at":"2026-08-11T04:00:00-07:00"}`), http.StatusOK)
	if tr := language(machine, "es"); tr["status"] != "machine" || tr["translated_at"] != "2026-08-11T11:00:00Z" {
		t.Errorf("machine translation provenance = %v / %v", tr["status"], tr["translated_at"])
	}

	edited := object(t, f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), `{"header":"Encabezado editado"}`), http.StatusOK)
	if tr := language(edited, "es"); tr["status"] != "edited" || tr["translated_at"] != formatInstant(testNow) {
		t.Errorf("defaulted provenance = %v / %v, want edited / %s", tr["status"], tr["translated_at"], formatInstant(testNow))
	}
	got := object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)
	if tr := language(got, "es"); tr["status"] != "edited" {
		t.Errorf("GET after a partial edit: status = %v, want edited (the latest write)", tr["status"])
	}

	// A legacy row: written with no provenance, as every pre-migration row is.
	if err := f.store.Alerts().UpsertTranslation(context.Background(), id, alerts.Translation{
		Language: "fr", Field: alerts.FieldHeader, Text: "En-tete", SourceSHA256: alerts.SourceHash("English header"),
	}, testNow); err != nil {
		t.Fatal(err)
	}
	got = object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)
	if tr := language(got, "fr"); tr["status"] != nil || tr["translated_at"] != nil {
		t.Errorf("legacy translation provenance = %v / %v, want null / null", tr["status"], tr["translated_at"])
	}

	for name, body := range map[string]string{
		"unknown status":        `{"header":"x","status":"robot"}`,
		"naive translated_at":   `{"header":"x","translated_at":"2026-08-11T11:00:00"}`,
		"garbage translated_at": `{"header":"x","translated_at":"yesterday"}`,
	} {
		if rec := f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/de"), body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400; body = %s", name, rec.Code, rec.Body.String())
		}
	}
	for _, tr := range f.storedAlert(t, id).Translations {
		if tr.Language == "de" {
			t.Errorf("a rejected PUT stored %+v", tr)
		}
	}
}

// TestAdminAlerts_Translations covers the per-field storage / per-language API
// mapping, and the staleness hash that decides whether the feed will ever show
// a translation to a rider.
func TestAdminAlerts_Translations(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, `{"header":"English header","description":"English description","start_time":"2026-08-15T14:00:00-07:00"}`)

	t.Run("header only leaves description null", func(t *testing.T) {
		got := object(t, f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), `{"header":"Encabezado"}`), http.StatusOK)
		assertKeys(t, "alert", got, alertJSONFields)
		tr := translationsOf(t, got)
		if len(tr) != 1 {
			t.Fatalf("translations = %v, want exactly one", tr)
		}
		assertKeys(t, "translation", tr[0], translationJSONFields)
		if v := str(t, tr[0], "language"); v != "es" {
			t.Errorf("language = %q, want es", v)
		}
		if v := str(t, tr[0], "header"); v != "Encabezado" {
			t.Errorf("header = %q", v)
		}
		if tr[0]["description"] != nil {
			t.Errorf("description = %v, want null (no translation for that field)", tr[0]["description"])
		}
	})

	t.Run("source hash is the current English of that field", func(t *testing.T) {
		f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/fr"), `{"header":"En-tete","description":"La description"}`)
		var checked int
		for _, tr := range f.storedAlert(t, id).Translations {
			if tr.Language != "fr" {
				continue
			}
			checked++
			var want string
			switch tr.Field {
			case alerts.FieldHeader:
				want = alerts.SourceHash("English header")
			case alerts.FieldDescription:
				want = alerts.SourceHash("English description")
			default:
				t.Fatalf("unexpected field %q", tr.Field)
			}
			// A wrong hash here is invisible in every API response and makes
			// the feed withhold the translation forever.
			if tr.SourceSHA256 != want {
				t.Errorf("%s SourceSHA256 = %q, want the hash of the current English text (%q)",
					tr.Field, tr.SourceSHA256, want)
			}
		}
		if checked != 2 {
			t.Errorf("stored fr rows = %d, want 2 (header and description)", checked)
		}
	})

	t.Run("re-upserting replaces the text", func(t *testing.T) {
		got := object(t, f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), `{"header":"Encabezado nuevo"}`), http.StatusOK)
		for _, tr := range translationsOf(t, got) {
			if str(t, tr, "language") == "es" {
				if v := str(t, tr, "header"); v != "Encabezado nuevo" {
					t.Errorf("es header = %q, want the replacement", v)
				}
			}
		}
	})

	t.Run("language tags are normalized", func(t *testing.T) {
		f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/DE"), `{"header":"Kopfzeile"}`)
		got := object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)
		var found bool
		for _, tr := range translationsOf(t, got) {
			switch str(t, tr, "language") {
			case "de":
				found = true
			case "DE":
				t.Error("language DE was stored unnormalized")
			}
		}
		if !found {
			t.Error("no de translation after PUT .../translations/DE")
		}
	})

	t.Run("translations are grouped per language", func(t *testing.T) {
		tr := translationsOf(t, object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK))
		seen := map[string]bool{}
		for _, one := range tr {
			lang := str(t, one, "language")
			if seen[lang] {
				t.Errorf("language %q appears twice; storage is per field but the API groups per language", lang)
			}
			seen[lang] = true
		}
		for _, lang := range []string{"es", "fr", "de"} {
			if !seen[lang] {
				t.Errorf("missing %q in %v", lang, tr)
			}
		}
	})

	t.Run("neither field is a 400", func(t *testing.T) {
		rec := f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/it"), `{}`)
		if got, want := errorText(t, rec, http.StatusBadRequest), "provide header and/or description"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	})

	t.Run("null fields are a 400", func(t *testing.T) {
		rec := f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/it"), `{"header":null,"description":null}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("a blank field is a 400 and writes nothing", func(t *testing.T) {
		for _, c := range []struct{ body, field string }{
			{`{"header":""}`, "header"},
			{`{"description":" \t"}`, "description"},
			{`{"header":"ok","description":""}`, "description"},
		} {
			rec := f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/pt"), c.body)
			assertContains(t, c.body, errorText(t, rec, http.StatusBadRequest), c.field+" must not be empty")
			got := object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)
			for _, tr := range translationsOf(t, got) {
				if str(t, tr, "language") == "pt" {
					t.Errorf("%s stored a pt translation: %v", c.body, tr)
				}
			}
		}
	})

	t.Run("unknown alert is a 404", func(t *testing.T) {
		rec := f.do(http.MethodPut, "/api/admin/v1/regions/1/alerts/99999/translations/es", `{"header":"x"}`)
		assertContains(t, "error", errorText(t, rec, http.StatusNotFound), "not found")
	})

	t.Run("delete removes every field row for the language", func(t *testing.T) {
		rec := f.do(http.MethodDelete, alertPath(regionPuget, id, "/translations/fr"), "")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body = %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Errorf("204 body = %q, want empty", rec.Body.String())
		}
		for _, tr := range f.storedAlert(t, id).Translations {
			if tr.Language == "fr" {
				t.Errorf("fr/%s survived the delete", tr.Field)
			}
		}
	})

	t.Run("deleting an absent language is a 404", func(t *testing.T) {
		rec := f.do(http.MethodDelete, alertPath(regionPuget, id, "/translations/nl"), "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("deleting on an unknown alert is a 404", func(t *testing.T) {
		rec := f.do(http.MethodDelete, "/api/admin/v1/regions/1/alerts/99999/translations/es", "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body = %s", rec.Code, rec.Body.String())
		}
	})

	// A tag that normalizes to nothing is the same malformed request whichever
	// method carries it. PUT must refuse it because an empty language would
	// store a translation row the feed emits with no language tag at all;
	// DELETE answers the same way rather than reporting 404 (which is what
	// "matched no rows" would otherwise produce) so identical input does not
	// get two different explanations.
	//
	// English is refused the same way: it is the alert's own text, and the
	// schema's CHECK constraint refuses an "en" row. That is a client mistake,
	// so it must be a 400, not the 500 storeError gives an unexpected store
	// error.
	t.Run("a blank or English language tag is a 400 on both methods", func(t *testing.T) {
		for _, tag := range []struct {
			path, want string
		}{
			{"%20", "language"},
			{"en", "non-English"},
			{"EN", "non-English"},
		} {
			for _, m := range []struct {
				method, body string
			}{
				{http.MethodPut, `{"header":"x"}`},
				{http.MethodDelete, ""},
			} {
				rec := f.do(m.method, alertPath(regionPuget, id, "/translations/"+tag.path), m.body)
				assertContains(t, m.method+" "+tag.path+" error", errorText(t, rec, http.StatusBadRequest), tag.want)
			}
		}
		for _, tr := range f.storedAlert(t, id).Translations {
			if alerts.NormalizeLanguage(tr.Language) == "" {
				t.Errorf("stored a translation with a blank language tag: %+v", tr)
			}
		}
	})
}

// TestAdminAlerts_TranslationStaleFlag follows one translation through the
// edit cycle the Rails review UI cares about: fresh after PUT, stale after
// the English it came from changes, fresh again after retranslation. A
// language with two fields is stale when either field is.
func TestAdminAlerts_TranslationStaleFlag(t *testing.T) {
	t.Parallel()

	f := newAdminFixture(t)
	id := f.createAlertIn(t, regionPuget, `{"header":"English header","description":"English description","start_time":"2026-08-15T14:00:00-07:00"}`)

	staleOf := func(t *testing.T, lang string) bool {
		t.Helper()
		for _, tr := range translationsOf(t, object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)) {
			if str(t, tr, "language") == lang {
				return boolean(t, tr, "stale")
			}
		}
		t.Fatalf("no %s translation", lang)
		return false
	}

	f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), `{"header":"Encabezado","description":"Detalle"}`)
	if staleOf(t, "es") {
		t.Error("fresh translation reported stale")
	}

	// Only the description changes; the header translation is still fresh,
	// but the language as a whole is not.
	f.do(http.MethodPatch, alertPath(regionPuget, id, ""), `{"description":"Edited description"}`)
	if !staleOf(t, "es") {
		t.Error("translation of an edited field reported fresh")
	}

	f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), `{"header":"Encabezado","description":"Detalle editado"}`)
	if staleOf(t, "es") {
		t.Error("retranslated language reported stale")
	}
}

// TestFormatInstant pins the global rule that response timestamps are RFC 3339
// UTC. The store happens to hand back UTC times today, so nothing that goes
// through it can catch a dropped .UTC() -- only a value carrying a real offset
// can.
func TestFormatInstant(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   time.Time
		want string
	}{
		{"offset is converted", time.Date(2026, 8, 15, 14, 0, 0, 0, time.FixedZone("PDT", -7*3600)), "2026-08-15T21:00:00Z"},
		{"positive offset is converted", time.Date(2026, 8, 16, 2, 45, 0, 0, time.FixedZone("NPT", 5*3600+45*60)), "2026-08-15T21:00:00Z"},
		{"already UTC", time.Date(2026, 8, 15, 21, 0, 0, 0, time.UTC), "2026-08-15T21:00:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := formatInstant(tt.in); got != tt.want {
				t.Errorf("formatInstant(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// recordingMux collects the patterns registerAdminRoutes registers.
type recordingMux struct {
	patterns []string
}

func (m *recordingMux) Handle(pattern string, _ http.Handler) {
	m.patterns = append(m.patterns, pattern)
}

// TestRegisterAdminRoutes_RegistersExactlyTheTable is the other half of the
// route-wiring assurance. TestAdminRoutes_EveryRouteRequiresASession proves
// every route *in the table* carries its middleware; this proves nothing is
// mounted that is not in the table. A bare mux.Handle added inside
// registerAdminRoutes would otherwise ship an admin handler with no session
// requirement that no test in this package could see, because http.ServeMux
// cannot be enumerated.
func TestRegisterAdminRoutes_RegistersExactlyTheTable(t *testing.T) {
	t.Parallel()

	// Every conditional route must be present in the Deps under test, or a
	// stray mux.Handle guarded by the same condition would go unnoticed.
	deps := Deps{
		Logger:         discardLogger(),
		AlertPushes:    failingAlertPushes{},
		AlertPushWaker: &recordingWaker{},
	}
	rec := &recordingMux{}
	registerAdminRoutes(rec, deps)

	want := make([]string, 0, len(adminRoutes(deps)))
	for _, rt := range adminRoutes(deps) {
		want = append(want, rt.pattern)
	}
	got := append([]string(nil), rec.patterns...)
	sort.Strings(got)
	sort.Strings(want)

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("registered patterns:\n  got  %v\n  want %v (exactly the adminRoutes table)", got, want)
	}
}

// ---------------------------------------------------------------------------
// store failures
// ---------------------------------------------------------------------------

// errStoreBroken is what the failing repositories below return; no part of it
// may ever appear in a response body.
var errStoreBroken = errors.New("database is locked")

// failingAlerts fails every call, so the handlers' store-error paths can be
// exercised without corrupting a real database. Every method fails: a
// repository that broke only on the call a test happened to pick would let a
// missed error check survive.
type failingAlerts struct{}

func (failingAlerts) Create(context.Context, alerts.NewAlert, time.Time) (alerts.Alert, error) {
	return alerts.Alert{}, errStoreBroken
}
func (failingAlerts) CopyAsDraft(context.Context, int64, int64, time.Time) (alerts.Alert, error) {
	return alerts.Alert{}, errStoreBroken
}
func (failingAlerts) Get(context.Context, int64) (alerts.Alert, error) {
	return alerts.Alert{}, errStoreBroken
}
func (failingAlerts) Update(context.Context, int64, alerts.Patch, time.Time) (alerts.Alert, error) {
	return alerts.Alert{}, errStoreBroken
}
func (failingAlerts) SetPublished(context.Context, int64, bool, time.Time) error {
	return errStoreBroken
}
func (failingAlerts) Delete(context.Context, int64) error { return errStoreBroken }
func (failingAlerts) List(context.Context, alerts.ListFilter) ([]alerts.Alert, error) {
	return nil, errStoreBroken
}
func (failingAlerts) Feed(context.Context, int64, bool, int) ([]alerts.Alert, error) {
	return nil, errStoreBroken
}
func (failingAlerts) UpsertTranslation(context.Context, int64, alerts.Translation, time.Time) error {
	return errStoreBroken
}
func (failingAlerts) UpsertTranslations(context.Context, int64, []alerts.Translation, time.Time) error {
	return errStoreBroken
}
func (failingAlerts) DeleteTranslation(context.Context, int64, string) error { return errStoreBroken }

// failingRegions fails every call, for the same reason failingAlerts does.
type failingRegions struct{}

func (failingRegions) Get(context.Context, int64) (regions.Region, error) {
	return regions.Region{}, errStoreBroken
}
func (failingRegions) List(context.Context) ([]regions.Region, error) { return nil, errStoreBroken }
func (failingRegions) UpsertFromDirectory(context.Context, []regions.Region, time.Time) error {
	return errStoreBroken
}
func (failingRegions) SetLocalFields(context.Context, int64, regions.LocalFields, time.Time) error {
	return errStoreBroken
}
func (failingRegions) PatchLocalFields(context.Context, int64, regions.LocalFieldPatch, time.Time) (regions.Region, error) {
	return regions.Region{}, errStoreBroken
}

// scopedRegions is failingRegions with a working Get, and only Get.
//
// It exists because the region scope calls Regions.Get before any scoped
// handler runs: with failingRegions the middleware would answer 500 first, and
// the sweep below would pass on sixteen of nineteen routes without ever
// reaching the handler error path it is written to pin. Every other method
// still fails, so the region handlers' own store errors are unaffected.
type scopedRegions struct{ failingRegions }

// Get answers for any id with the region concreteRoute addresses, so the
// scope resolves and the request lands in the handler.
func (scopedRegions) Get(_ context.Context, id int64) (regions.Region, error) {
	return regions.Region{
		ID: id, Name: "Scoped", DefaultAgencyID: "1", Timezone: "America/Los_Angeles",
	}, nil
}

// failingLiveActivities fails every call the admin snapshot makes; the
// rider-facing and updater methods are never reached by the sweep.
type failingLiveActivities struct{ liveactivities.Repository }

func (failingLiveActivities) SnapshotWithActive(context.Context, int64, time.Time, time.Time, liveactivities.ActivePageRequest) (liveactivities.ActivePage, error) {
	return liveactivities.ActivePage{}, errStoreBroken
}

// failingGateway fails every read.
type failingGateway struct{ gateway.Repository }

func (failingGateway) LatestProbe(context.Context, time.Time) (gateway.Probe, bool, error) {
	return gateway.Probe{}, false, errStoreBroken
}
func (failingGateway) Uptime(context.Context, time.Time, time.Time) (int64, int64, error) {
	return 0, 0, errStoreBroken
}

// failingDeliveries fails every console read.
type failingDeliveries struct{ deliveries.Repository }

func (failingDeliveries) SummaryInputs(context.Context, int64, time.Time, time.Time, time.Duration, int, deliveries.APNSEnvironment) (deliveries.SummaryInputs, error) {
	return deliveries.SummaryInputs{}, errStoreBroken
}
func (failingDeliveries) ListWithCount(context.Context, deliveries.Filter, int, int) ([]deliveries.Row, int64, error) {
	return nil, 0, errStoreBroken
}
func (failingDeliveries) ExportSnapshot(context.Context, deliveries.Filter, int, func([]deliveries.Row) error) error {
	return errStoreBroken
}

// failingSurveys fails every call, for the same reason failingAlerts does:
// every method fails, so the sweep below cannot pass on a route by accident
// because the one method it happened to reach still worked.
type failingSurveys struct{}

func (failingSurveys) CreateStudy(context.Context, int64, string, string, time.Time) (surveys.Study, error) {
	return surveys.Study{}, errStoreBroken
}
func (failingSurveys) GetStudy(context.Context, int64) (surveys.Study, error) {
	return surveys.Study{}, errStoreBroken
}
func (failingSurveys) ListStudies(context.Context, int64) ([]surveys.Study, error) {
	return nil, errStoreBroken
}
func (failingSurveys) UpdateStudy(context.Context, int64, int64, string, string, time.Time) (surveys.Study, error) {
	return surveys.Study{}, errStoreBroken
}
func (failingSurveys) PatchStudy(context.Context, int64, int64, surveys.StudyPatch, time.Time) (surveys.Study, error) {
	return surveys.Study{}, errStoreBroken
}
func (failingSurveys) DeleteStudy(context.Context, int64, int64) error { return errStoreBroken }
func (failingSurveys) CreateSurvey(context.Context, int64, surveys.Definition, time.Time) (surveys.Survey, error) {
	return surveys.Survey{}, errStoreBroken
}
func (failingSurveys) CreateSurveyInRegion(context.Context, int64, int64, surveys.Definition, time.Time) (surveys.Survey, error) {
	return surveys.Survey{}, errStoreBroken
}
func (failingSurveys) GetSurvey(context.Context, int64) (surveys.Survey, error) {
	return surveys.Survey{}, errStoreBroken
}
func (failingSurveys) ListSurveys(context.Context, int64) ([]surveys.Survey, error) {
	return nil, errStoreBroken
}
func (failingSurveys) ListSurveysWithCounts(context.Context, int64) ([]surveys.SurveyWithCount, error) {
	return nil, errStoreBroken
}
func (failingSurveys) ListActiveSurveys(context.Context, int64, time.Time) ([]surveys.Survey, error) {
	return nil, errStoreBroken
}
func (failingSurveys) UpdateSurvey(context.Context, int64, surveys.Definition, time.Time) (surveys.Survey, error) {
	return surveys.Survey{}, errStoreBroken
}
func (failingSurveys) DeleteSurvey(context.Context, int64) error { return errStoreBroken }

func (failingSurveys) DeleteSurveyIfEmpty(context.Context, int64) (int64, error) {
	return 0, errStoreBroken
}
func (failingSurveys) CountResponses(context.Context, int64) (int64, error) {
	return 0, errStoreBroken
}
func (failingSurveys) CountResponsesByUser(context.Context, int64, string) (int64, error) {
	return 0, errStoreBroken
}
func (failingSurveys) CreateResponse(context.Context, surveys.NewResponse, time.Time) (surveys.Response, error) {
	return surveys.Response{}, errStoreBroken
}
func (failingSurveys) CreateResponseCapped(context.Context, surveys.NewResponse, time.Time, int64) (surveys.Response, error) {
	return surveys.Response{}, errStoreBroken
}
func (failingSurveys) GetResponse(context.Context, string) (surveys.Response, error) {
	return surveys.Response{}, errStoreBroken
}
func (failingSurveys) AmendResponse(context.Context, string, []surveys.Answer, time.Time) (surveys.Response, error) {
	return surveys.Response{}, errStoreBroken
}
func (failingSurveys) ListResponses(context.Context, int64) ([]surveys.Response, error) {
	return nil, errStoreBroken
}
func (failingSurveys) ResponseCoverage(context.Context, int64, int64) (surveys.ResponseCoverage, error) {
	return surveys.ResponseCoverage{}, errStoreBroken
}
func (failingSurveys) ListResponsesPageWithCount(context.Context, int64, surveys.ResponseCursor, int) ([]surveys.Response, int64, error) {
	return nil, 0, errStoreBroken
}
func (failingSurveys) ListResponsesOffsetWithCount(context.Context, int64, int, int) ([]surveys.Response, int64, error) {
	return nil, 0, errStoreBroken
}
func (failingSurveys) ExportResponsesSnapshot(context.Context, int64, func(func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error) error {
	return errStoreBroken
}
func (failingSurveys) GetResponseInRegion(context.Context, int64, string) (surveys.Response, error) {
	return surveys.Response{}, errStoreBroken
}

// failingGhostBus fails every call, for the same reason failingAlerts does:
// every method fails, so the sweep below cannot pass on a route by accident
// because the one method it happened to reach still worked.
type failingGhostBus struct{}

func (failingGhostBus) Create(context.Context, ghostbus.NewReport, time.Time) (ghostbus.Report, error) {
	return ghostbus.Report{}, errStoreBroken
}
func (failingGhostBus) ListPendingSnapshots(context.Context, int64) ([]ghostbus.Report, error) {
	return nil, errStoreBroken
}
func (failingGhostBus) MarkSnapshotCaptured(context.Context, int64, string, time.Time) error {
	return errStoreBroken
}
func (failingGhostBus) MarkSnapshotUnavailable(context.Context, int64, time.Time) error {
	return errStoreBroken
}
func (failingGhostBus) RecordSnapshotFailure(context.Context, int64, time.Time) (int64, error) {
	return 0, errStoreBroken
}
func (failingGhostBus) ListForExport(context.Context, int64, ghostbus.ExportWindow) ([]ghostbus.Report, error) {
	return nil, errStoreBroken
}
func (failingGhostBus) ListForExportPage(context.Context, int64, ghostbus.ExportWindow, int64, int) ([]ghostbus.Report, error) {
	return nil, errStoreBroken
}
func (failingGhostBus) TripReportCounts(context.Context, int64, ghostbus.ExportWindow) (map[ghostbus.TripKey]int, error) {
	return nil, errStoreBroken
}
func (failingGhostBus) GetByPublicID(context.Context, int64, string) (ghostbus.Report, error) {
	return ghostbus.Report{}, errStoreBroken
}

// failingAlarms fails every call, for the same reason failingAlerts does:
// every method fails, so the sweep below cannot pass on a route by accident
// because the one method it happened to reach still worked.
type failingAlarms struct{}

func (failingAlarms) Create(context.Context, alarms.NewAlarm, int64, time.Time) (alarms.Alarm, error) {
	return alarms.Alarm{}, errStoreBroken
}
func (failingAlarms) FindV1(context.Context, alarms.V1Key) (alarms.Alarm, error) {
	return alarms.Alarm{}, errStoreBroken
}
func (failingAlarms) Delete(context.Context, int64, string) error { return errStoreBroken }
func (failingAlarms) DeleteByID(context.Context, int64) error     { return errStoreBroken }
func (failingAlarms) List(context.Context) ([]alarms.Alarm, error) {
	return nil, errStoreBroken
}
func (failingAlarms) CountByUserPushID(context.Context, string) (int64, error) {
	return 0, errStoreBroken
}
func (failingAlarms) ListDue(context.Context, time.Time, int) ([]alarms.Alarm, error) {
	return nil, errStoreBroken
}
func (failingAlarms) Defer(context.Context, int64, time.Time) error { return errStoreBroken }
func (failingAlarms) RecordFailure(context.Context, int64) (int64, error) {
	return 0, errStoreBroken
}
func (failingAlarms) ResetFailures(context.Context, int64) error { return errStoreBroken }
func (failingAlarms) ListByRegion(context.Context, int64) ([]alarms.Alarm, error) {
	return nil, errStoreBroken
}
func (failingAlarms) ListByRegionPageWithCount(context.Context, int64, int64, int) ([]alarms.Alarm, int64, error) {
	return nil, 0, errStoreBroken
}
func (failingAlarms) ListByRegionOffsetWithCount(context.Context, int64, int, int, bool) ([]alarms.Alarm, int64, error) {
	return nil, 0, errStoreBroken
}
func (failingAlarms) QueueSummary(context.Context, int64, time.Time) (alarms.QueueSummary, error) {
	return alarms.QueueSummary{}, errStoreBroken
}
func (failingAlarms) GetInRegion(context.Context, int64, int64) (alarms.Alarm, error) {
	return alarms.Alarm{}, errStoreBroken
}

// failingAPIKeys fails every call, so the key-management handlers' own
// store-error paths are swept alongside the other six repositories. Without
// it those three routes are not merely untested here -- they are absent from
// adminRoutes entirely, since the family registers only when Deps.APIKeys is
// set, so the sweep would walk past the one family that mints live
// credentials.
type failingAPIKeys struct{}

func (failingAPIKeys) CreateRegionKey(context.Context, int64, string, string, apikey.Scopes, apikey.Actor, time.Time) (apikey.RegionKey, error) {
	return apikey.RegionKey{}, errStoreBroken
}

func (failingAPIKeys) GetRegionKeyByHash(context.Context, string) (apikey.RegionKey, error) {
	return apikey.RegionKey{}, errStoreBroken
}

func (failingAPIKeys) ListRegionKeys(context.Context, int64) ([]apikey.RegionKey, error) {
	return nil, errStoreBroken
}

func (failingAPIKeys) ListRegionKeysByCreator(context.Context, apikey.Actor) ([]apikey.RegionKey, error) {
	return nil, errStoreBroken
}

func (failingAPIKeys) RevokeRegionKey(context.Context, int64, int64, apikey.Actor, time.Time) error {
	return errStoreBroken
}

func (failingAPIKeys) RevokeRegionKeysByCreator(context.Context, apikey.Actor, apikey.Actor, time.Time) ([]int64, error) {
	return nil, errStoreBroken
}

func (failingAPIKeys) TouchRegionKey(context.Context, int64, time.Time) error { return errStoreBroken }

func (failingAPIKeys) CreatePrincipal(context.Context, string, string, time.Time) (apikey.ServicePrincipal, error) {
	return apikey.ServicePrincipal{}, errStoreBroken
}

func (failingAPIKeys) GetPrincipalByHash(context.Context, string) (apikey.ServicePrincipal, error) {
	return apikey.ServicePrincipal{}, errStoreBroken
}

func (failingAPIKeys) ListPrincipals(context.Context) ([]apikey.ServicePrincipal, error) {
	return nil, errStoreBroken
}

func (failingAPIKeys) RevokePrincipal(context.Context, int64, time.Time) error { return errStoreBroken }

func (failingAPIKeys) TouchPrincipal(context.Context, int64, time.Time) error { return errStoreBroken }

// TestAdminAPI_StoreFailuresAre500 pins the last rule of the API contract: a
// broken store is a logged 500 with one fixed body on every route, never a 4xx
// that would send an operator hunting for a client mistake, and never the
// driver's own message on the client's screen.
//
// Regions.Get deliberately SUCCEEDS here (scopedRegions): the region scope
// runs before every scoped handler, so a failing Get would answer 500 from the
// middleware and this sweep would never reach the handler error paths it
// exists to pin. The scope's own 500 is covered separately by
// TestRequireRegion_StoreFailureIs500.
func TestAdminAPI_StoreFailuresAre500(t *testing.T) {
	t.Parallel()

	repo := newStubAuth()
	repo.addUser("admin", testHash())
	// One Deps builds the router and supplies the table, so the routes swept
	// are exactly the routes served -- including the conditional push routes,
	// whose repositories fail here like every other.
	deps := Deps{
		Alerts:         failingAlerts{},
		Regions:        scopedRegions{},
		Auth:           repo,
		Now:            func() time.Time { return testNow },
		Logger:         discardLogger(),
		Sleep:          func(time.Duration) {},
		PushRegs:       failingPushRegs{},
		AlertPushes:    failingAlertPushes{},
		AlertPushWaker: &recordingWaker{},
		Surveys:        failingSurveys{},
		GhostBus:       failingGhostBus{},
		Alarms:         failingAlarms{},
		APIKeys:        failingAPIKeys{},
		LiveActivities: failingLiveActivities{},
		Deliveries:     failingDeliveries{},
		Gateway:        failingGateway{},
	}
	h := NewRouter(deps)
	cookie := adminLogin(t, h)

	for _, rt := range adminRoutes(deps) {
		if strings.HasSuffix(rt.pattern, "/session") {
			continue // the session routes do not touch these two stores
		}
		if rt.pattern == "GET /api/admin/v1/regions/{regionId}" {
			// The one scoped route with no store call of its own: it renders
			// the region the middleware already loaded, so there is no
			// handler error path here to break.
			continue
		}
		method, target := concreteRoute(t, rt.pattern)
		if strings.HasSuffix(target, "/push_registrations") {
			target += "?test_device=true" // the only listing; anything else is a 400 before the store
		}
		body := ""
		switch {
		case method == http.MethodPost && strings.HasSuffix(target, "/alerts"):
			body = minimalAlertBody("x")
		case method == http.MethodPatch && strings.Contains(target, "/alerts/"):
			body = `{"header":"x"}`
		case method == http.MethodPost && strings.HasSuffix(target, "/studies"):
			body = `{"name":"x"}`
		case method == http.MethodPatch && strings.Contains(target, "/studies/"):
			body = `{"name":"x"}`
		case method == http.MethodPost && strings.HasSuffix(target, "/api_keys"):
			body = `{"name":"x"}`
		case method == http.MethodPost && strings.HasSuffix(target, "/surveys"):
			body = `{"study_id":1,"name":"x"}`
		case method == http.MethodPut && strings.Contains(target, "/surveys/"):
			body = `{"name":"x"}`
		case method == http.MethodPatch:
			body = `{"default_agency_id":"x"}`
		case method == http.MethodPut:
			body = `{"header":"x"}`
		}

		rec := sendTo(h, method, target, body, cookie)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s %s: status = %d, want 500; body = %s", method, target, rec.Code, rec.Body.String())
			continue
		}
		if got, want := bodyText(rec), `{"error":"internal error"}`; got != want {
			t.Errorf("%s %s: body = %q, want %q", method, target, got, want)
		}
		if strings.Contains(rec.Body.String(), errStoreBroken.Error()) {
			t.Errorf("%s %s leaked the store error: %s", method, target, rec.Body.String())
		}
	}
}

// TestNewRouter_RequiresTheAdminStores extends the fail-loud startup guard to
// the two stores the admin handlers dereference. Without it, a router wired
// with Auth but no Alerts or Regions accepts the first admin request and
// nil-derefs inside the handler, which net/http recovers per connection: the
// operator sees a reset request some time after deployment instead of a
// startup error with a stack trace.
func TestNewRouter_RequiresTheAdminStores(t *testing.T) {
	t.Parallel()

	base := func() Deps {
		return Deps{
			Alerts:  failingAlerts{},
			Regions: failingRegions{},
			Auth:    newStubAuth(),
			Now:     func() time.Time { return testNow },
			Logger:  discardLogger(),
		}
	}

	tests := []struct {
		name   string
		mutate func(*Deps)
		want   []string
	}{
		{"alerts missing", func(d *Deps) { d.Alerts = nil }, []string{"Deps.Alerts"}},
		{"regions missing", func(d *Deps) { d.Regions = nil }, []string{"Deps.Regions"}},
		{
			"everything missing names everything",
			func(d *Deps) { d.Alerts, d.Regions, d.Now = nil, nil, nil },
			[]string{"Deps.Now", "Deps.Alerts", "Deps.Regions"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("NewRouter returned normally with a required admin dependency missing")
				}
				msg, ok := r.(string)
				if !ok {
					t.Fatalf("panic value = %v (%T), want a string message", r, r)
				}
				assertContains(t, "panic message", msg, tt.want...)
			}()
			deps := base()
			tt.mutate(&deps)
			NewRouter(deps)
		})
	}

	t.Run("a fully wired admin router does not panic", func(t *testing.T) {
		t.Parallel()
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("NewRouter panicked with every dependency set: %v", r)
			}
		}()
		NewRouter(base())
	})
}

// TestParseInstantJSON is the unit-level guard on the rule the whole timestamp
// contract rests on: a naive datetime is rejected, never guessed at. Guessing
// would place an alert hours from where its author meant it.
func TestParseInstantJSON(t *testing.T) {
	t.Parallel()

	region := regions.Region{ID: 7, Timezone: "America/Los_Angeles"}

	t.Run("an explicit offset is required", func(t *testing.T) {
		assertNaiveInstantsRejected(t, region)
	})

	t.Run("offsets are normalized to UTC", func(t *testing.T) {
		assertOffsetNormalizedToUTC(t, region)
	})

	t.Run("Z counts as an explicit offset", func(t *testing.T) {
		if _, err := parseInstantJSON("2026-08-15T21:00:00Z", region); err != nil {
			t.Errorf("parseInstantJSON(Z form): %v", err)
		}
	})

	// A region with no timezone used to render as "region 16 is configured as
	// :" -- a sentence that stops mid-clause and reads like a bug in the error
	// message rather than the fact it is reporting.
	t.Run("an unconfigured timezone reads as a sentence", func(t *testing.T) {
		assertUnconfiguredZoneReadsAsSentence(t)
	})
}

// assertNaiveInstantsRejected walks every input that lacks an explicit
// offset and pins both halves of the contract: the parse fails, and the
// error names the region timezone the author would otherwise have guessed.
func assertNaiveInstantsRejected(t *testing.T, region regions.Region) {
	t.Helper()
	for _, in := range []string{
		"2026-08-15T14:00:00",
		"2026-08-15 14:00:00-07:00",
		"2026-08-15",
		"",
		"tomorrow",
	} {
		got, err := parseInstantJSON(in, region)
		if err == nil {
			t.Errorf("parseInstantJSON(%q) = %v, nil; want an error naming the region timezone", in, got)
			continue
		}
		assertContains(t, fmt.Sprintf("parseInstantJSON(%q) error", in), err.Error(),
			"RFC 3339", "explicit offset", "region 7", "America/Los_Angeles")
	}
}

// assertOffsetNormalizedToUTC pins that an accepted instant comes back as
// the same moment expressed in UTC.
func assertOffsetNormalizedToUTC(t *testing.T, region regions.Region) {
	t.Helper()
	got, err := parseInstantJSON("2026-08-15T14:00:00-07:00", region)
	if err != nil {
		t.Fatalf("parseInstantJSON: %v", err)
	}
	if want := time.Date(2026, 8, 15, 21, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("= %v, want %v", got, want)
	}
	if got.Location() != time.UTC {
		t.Errorf("location = %v, want UTC", got.Location())
	}
}

// assertUnconfiguredZoneReadsAsSentence pins the wording of the rejection
// for a region whose timezone was never synced.
func assertUnconfiguredZoneReadsAsSentence(t *testing.T) {
	t.Helper()
	_, err := parseInstantJSON("2026-08-15T14:00:00", regions.Region{ID: 16})
	if err == nil {
		t.Fatal("parseInstantJSON accepted a naive datetime")
	}
	assertContains(t, "unconfigured-zone error", err.Error(),
		"RFC 3339", "explicit offset", "region 16 has no configured timezone")
	if strings.Contains(err.Error(), "configured as :") {
		t.Errorf("error still has the truncated clause: %v", err)
	}
}

type sameSecondProvenanceCase struct {
	name       string
	initStatus string
	step       time.Duration
	patchBody  string
	wantStatus string
}

// TestAdminAlerts_SameSecondPartialTranslationEditReadsEdited pins that a
// partial human edit saved within the same whole-second SQLite tick as an
// earlier machine translation reports "edited" on PUT, GET /alerts/{id}, and
// GET /alerts?include=translations regardless of SQL field ordering.
func TestAdminAlerts_SameSecondPartialTranslationEditReadsEdited(t *testing.T) {
	t.Parallel()
	cases := []sameSecondProvenanceCase{
		{
			name:       "header edited within same SQLite second",
			initStatus: alerts.TranslationMachine,
			step:       500 * time.Millisecond,
			patchBody:  `{"header":"Encabezado editado"}`,
			wantStatus: alerts.TranslationEdited,
		},
		{
			name:       "description edited within same SQLite second",
			initStatus: alerts.TranslationMachine,
			step:       500 * time.Millisecond,
			patchBody:  `{"description":"Detalle editado"}`,
			wantStatus: alerts.TranslationEdited,
		},
		{
			name:       "later second machine overwrite beats earlier edit",
			initStatus: alerts.TranslationEdited,
			step:       time.Second,
			patchBody:  `{"header":"Auto","status":"machine"}`,
			wantStatus: alerts.TranslationMachine,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			verifySameSecondProvenance(t, tc)
		})
	}
}

func verifySameSecondProvenance(t *testing.T, tc sameSecondProvenanceCase) {
	t.Helper()
	now := testNow
	f := newAdminFixtureWithDeps(t, func(d *Deps) { d.Now = func() time.Time { return now } })
	id := f.createAlertIn(t, regionPuget, `{"header":"English header","description":"English description","start_time":"2026-08-15T14:00:00-07:00"}`)

	initBody := fmt.Sprintf(`{"header":"Encabezado","description":"Detalle","status":%q}`, tc.initStatus)
	object(t, f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), initBody), http.StatusOK)

	now = now.Add(tc.step)
	wantAt := formatInstant(now.Truncate(time.Second))

	putResp := object(t, f.do(http.MethodPut, alertPath(regionPuget, id, "/translations/es"), tc.patchBody), http.StatusOK)
	assertLangProvenance(t, translationsOf(t, putResp), "PUT", tc.wantStatus, wantAt)

	getResp := object(t, f.do(http.MethodGet, alertPath(regionPuget, id, ""), ""), http.StatusOK)
	assertLangProvenance(t, translationsOf(t, getResp), "GET", tc.wantStatus, wantAt)

	listResp := array(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/alerts?include=translations", ""), http.StatusOK)
	if len(listResp) != 1 {
		t.Fatalf("list len = %d, want 1", len(listResp))
	}
	assertLangProvenance(t, translationsOf(t, listResp[0]), "LIST?include=translations", tc.wantStatus, wantAt)
}

func assertLangProvenance(t *testing.T, trs []map[string]any, source, wantStatus, wantAt string) {
	t.Helper()
	for _, tr := range trs {
		if tr["language"] != "es" {
			continue
		}
		if tr["status"] != wantStatus || tr["translated_at"] != wantAt {
			t.Errorf("%s es provenance = (%v, %v), want (%q, %q)", source, tr["status"], tr["translated_at"], wantStatus, wantAt)
		}
		return
	}
	t.Fatalf("%s: no es translation in %v", source, trs)
}

type groupedProvenanceCase struct {
	name       string
	rows       []alerts.Translation
	wantStatus string
	wantAt     string
}

// TestGroupTranslations_ProvenanceTieBreaking directly verifies tie-breaking
// and timestamp precedence in groupTranslations regardless of field ordering.
func TestGroupTranslations_ProvenanceTieBreaking(t *testing.T) {
	t.Parallel()
	t0 := testNow
	t1 := testNow.Add(time.Second)
	cases := []groupedProvenanceCase{
		{
			name: "equal timestamps: description machine then header edited",
			rows: []alerts.Translation{
				{Language: "es", Field: alerts.FieldDescription, Text: "d", Status: alerts.TranslationMachine, TranslatedAt: &t0},
				{Language: "es", Field: alerts.FieldHeader, Text: "h", Status: alerts.TranslationEdited, TranslatedAt: &t0},
			},
			wantStatus: alerts.TranslationEdited,
			wantAt:     formatInstant(t0),
		},
		{
			name: "equal timestamps: description edited then header machine",
			rows: []alerts.Translation{
				{Language: "es", Field: alerts.FieldDescription, Text: "d", Status: alerts.TranslationEdited, TranslatedAt: &t0},
				{Language: "es", Field: alerts.FieldHeader, Text: "h", Status: alerts.TranslationMachine, TranslatedAt: &t0},
			},
			wantStatus: alerts.TranslationEdited,
			wantAt:     formatInstant(t0),
		},
		{
			name: "equal timestamps: unknown then machine",
			rows: []alerts.Translation{
				{Language: "es", Field: alerts.FieldDescription, Text: "d", Status: "", TranslatedAt: &t0},
				{Language: "es", Field: alerts.FieldHeader, Text: "h", Status: alerts.TranslationMachine, TranslatedAt: &t0},
			},
			wantStatus: alerts.TranslationMachine,
			wantAt:     formatInstant(t0),
		},
		{
			name: "nil timestamps: description machine then header edited",
			rows: []alerts.Translation{
				{Language: "es", Field: alerts.FieldDescription, Text: "d", Status: alerts.TranslationMachine},
				{Language: "es", Field: alerts.FieldHeader, Text: "h", Status: alerts.TranslationEdited},
			},
			wantStatus: alerts.TranslationEdited,
		},
		{
			name: "nil timestamps: description unknown then header machine",
			rows: []alerts.Translation{
				{Language: "es", Field: alerts.FieldDescription, Text: "d"},
				{Language: "es", Field: alerts.FieldHeader, Text: "h", Status: alerts.TranslationMachine},
			},
			wantStatus: alerts.TranslationMachine,
		},
		{
			name: "stamped beats untimestamped even when stamped is machine",
			rows: []alerts.Translation{
				{Language: "es", Field: alerts.FieldDescription, Text: "d", Status: alerts.TranslationEdited},
				{Language: "es", Field: alerts.FieldHeader, Text: "h", Status: alerts.TranslationMachine, TranslatedAt: &t0},
			},
			wantStatus: alerts.TranslationMachine,
			wantAt:     formatInstant(t0),
		},
		{
			name: "strictly newer timestamp beats edited",
			rows: []alerts.Translation{
				{Language: "es", Field: alerts.FieldDescription, Text: "d", Status: alerts.TranslationEdited, TranslatedAt: &t0},
				{Language: "es", Field: alerts.FieldHeader, Text: "h", Status: alerts.TranslationMachine, TranslatedAt: &t1},
			},
			wantStatus: alerts.TranslationMachine,
			wantAt:     formatInstant(t1),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertGroupedProvenance(t, tc)
		})
	}
}

func assertGroupedProvenance(t *testing.T, tc groupedProvenanceCase) {
	t.Helper()
	got := groupTranslations(alerts.Alert{Translations: tc.rows})
	if len(got) != 1 {
		t.Fatalf("len(groupTranslations) = %d, want 1", len(got))
	}
	var gotStatus, gotAt string
	if got[0].Status != nil {
		gotStatus = *got[0].Status
	}
	if got[0].TranslatedAt != nil {
		gotAt = *got[0].TranslatedAt
	}
	if gotStatus != tc.wantStatus || gotAt != tc.wantAt {
		t.Errorf("provenance = (%q, %q), want (%q, %q)", gotStatus, gotAt, tc.wantStatus, tc.wantAt)
	}
}

type interceptUpdateAlerts struct {
	alerts.Repository
	once       sync.Once
	beforeSave func(id int64)
}

func (r *interceptUpdateAlerts) Update(ctx context.Context, id int64, p alerts.Patch, now time.Time) (alerts.Alert, error) {
	if r.beforeSave != nil {
		r.once.Do(func() { r.beforeSave(id) })
	}
	return r.Repository.Update(ctx, id, p, now)
}

func TestAdminAlerts_ConcurrentDisjointWindowPatch(t *testing.T) {
	t.Parallel()

	t.Run("interleaved window conflict returns 400 without sqlite framing", func(t *testing.T) {
		t.Parallel()

		var wrapped *interceptUpdateAlerts
		f := newAdminFixtureWithDeps(t, func(d *Deps) {
			wrapped = &interceptUpdateAlerts{Repository: d.Alerts}
			d.Alerts = wrapped
		})

		id := f.createAlertIn(t, regionPuget,
			`{"header":"windowed","start_time":"2026-08-15T14:00:00Z","end_time":"2026-08-20T14:00:00Z"}`)

		earlierEnd := time.Date(2026, 8, 18, 14, 0, 0, 0, time.UTC)
		var peerErr error
		wrapped.beforeSave = func(alertID int64) {
			_, peerErr = wrapped.Repository.Update(context.Background(), alertID, alerts.Patch{
				EndTime: &earlierEnd,
			}, testNow)
		}

		rec := f.do(http.MethodPatch, alertPath(regionPuget, id, ""),
			`{"start_time":"2026-08-19T14:00:00Z"}`)
		if peerErr != nil {
			t.Fatalf("peer Update failed: %v", peerErr)
		}
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		msg := errorText(t, rec, http.StatusBadRequest)
		if !strings.Contains(msg, "must be after start") {
			t.Errorf("error = %q, want substring %q", msg, "must be after start")
		}
		if strings.Contains(msg, "sqlite:") {
			t.Errorf("error = %q leaked store prefix", msg)
		}
	})

	t.Run("concurrent disjoint HTTP PATCHes never return 500", func(t *testing.T) {
		t.Parallel()

		f := newAdminFixture(t)
		const rounds = 20
		for i := range rounds {
			id := f.createAlertIn(t, regionPuget,
				`{"header":"windowed","start_time":"2026-08-15T14:00:00Z","end_time":"2026-08-20T14:00:00Z"}`)
			path := alertPath(regionPuget, id, "")

			start := make(chan struct{})
			type result struct {
				code int
				body string
			}
			resCh := make(chan result, 2)
			var wg sync.WaitGroup
			for _, body := range []string{
				`{"start_time":"2026-08-19T14:00:00Z"}`,
				`{"end_time":"2026-08-18T14:00:00Z"}`,
			} {
				wg.Add(1)
				go func(payload string) {
					defer wg.Done()
					<-start
					rec := f.do(http.MethodPatch, path, payload)
					resCh <- result{code: rec.Code, body: rec.Body.String()}
				}(body)
			}
			close(start)
			wg.Wait()
			close(resCh)

			for res := range resCh {
				if res.code != http.StatusOK && res.code != http.StatusBadRequest {
					t.Fatalf("round %d: status = %d, want 200 or 400; body = %s", i, res.code, res.body)
				}
				if strings.Contains(res.body, "sqlite:") {
					t.Errorf("round %d: response leaked store prefix: %s", i, res.body)
				}
			}
			stored := f.storedAlert(t, id)
			if stored.EndTime == nil || !stored.EndTime.After(stored.StartTime) {
				t.Fatalf("round %d: stored window invariant violated: start=%v end=%v", i, stored.StartTime, stored.EndTime)
			}
		}
	})
}

func (failingGhostBus) ExportWindowSnapshot(context.Context, int64, ghostbus.ExportWindow, func(map[ghostbus.TripKey]int, func(int64, int) ([]ghostbus.Report, error)) error) error {
	return errStoreBroken
}
