package regions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

// ErrResponseTooLarge is the sentinel wrapped into the error Fetch returns
// when the response body exceeds ClientOptions.MaxBytes, distinguishing that
// failure from an ordinary malformed-JSON or transport error.
var ErrResponseTooLarge = errors.New("regions: response too large")

// ClientOptions bounds a directory fetch. Every field here is a security
// control, not a tuning knob: this is an unauthenticated ingest path from
// infrastructure the operator does not control, fetched at boot and hourly,
// whose contents populate the serving path.
type ClientOptions struct {
	// Timeout bounds the whole request. Go's default http.Client has no
	// timeout at all, so a tarpitting host would otherwise hang the fetch
	// forever.
	Timeout time.Duration

	// MaxBytes caps the response body. The real document is ~100 KB; an
	// unbounded read hands a hostile or compromised host a free memory
	// amplifier.
	MaxBytes int64

	// MaxEntries caps the number of directory entries accepted in one
	// document.
	MaxEntries int

	// MaxFieldLen caps the length of every stored string field.
	MaxFieldLen int

	// HTTPClient, if set, is used instead of a client constructed from
	// Timeout. Tests supply this to point at an httptest server; production
	// callers normally leave it nil.
	HTTPClient *http.Client

	// Logger receives debug entries when a malformed or invalid directory row
	// is skipped during Fetch. Nil defaults to slog.Default().
	Logger *slog.Logger
}

// DefaultClientOptions are sized for the real directory (~100 KB, ~50
// entries).
//
// These are not tuning knobs, they are the defence. This is an
// unauthenticated ingest path from infrastructure the operator does not
// control, running at boot and hourly, whose contents populate the serving
// path.
func DefaultClientOptions() ClientOptions {
	return ClientOptions{
		Timeout:     30 * time.Second, // Go's default client has NO timeout
		MaxBytes:    5 << 20,          // an unbounded read is a memory amplifier
		MaxEntries:  10_000,
		MaxFieldLen: 512,
	}
}

// Client fetches and validates the regions directory document.
type Client struct {
	url    string
	opts   ClientOptions
	http   *http.Client
	logger *slog.Logger

	lastVerified atomic.Pointer[directorySnapshot]
}

// directorySnapshot pairs the ETag with the validated response body. Decode
// the body again on 304 so callers cannot mutate shared Region values.
type directorySnapshot struct {
	etag string
	body []byte
}

// NewClient builds a Client for the directory document at url. If
// opts.HTTPClient is nil, a client is constructed using opts.Timeout.
func NewClient(url string, opts ClientOptions) *Client {
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: opts.Timeout}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{url: url, opts: opts, http: httpClient, logger: logger}
}

// directoryResponse is the top-level shape of regions-v3.json:
//
//	{"version":3,"code":200,"text":"OK","data":{"list":[ ... ]}}
//
// The real document carries many more fields (bounds, analytics ids, contact
// info, ...) that this type does not name; encoding/json ignores unknown
// fields by default, so they are dropped harmlessly.
type directoryResponse struct {
	Code *int `json:"code"`
	Data struct {
		List []json.RawMessage `json:"list"`
	} `json:"data"`
}

// directoryEntry is one region as the directory document represents it. The
// document carries no timezone, default agency id or OBA API key -- those are
// locally managed, which is why they are absent here too.
type directoryEntry struct {
	ID             int64            `json:"id"`
	RegionName     string           `json:"regionName"`
	OBABaseURL     string           `json:"obaBaseUrl"`
	SidecarBaseURL string           `json:"sidecarBaseUrl"`
	Language       string           `json:"language"`
	Active         bool             `json:"active"`
	Bounds         []directoryBound `json:"bounds"`
}

// directoryBound is one rectangle of a region's coverage. lat/lon is the
// rectangle's center, not a corner. Spans are pointers-free because a missing
// span legitimately means zero area, unlike a missing center.
type directoryBound struct {
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	LatSpan float64 `json:"latSpan"`
	LonSpan float64 `json:"lonSpan"`
}

// UnmarshalJSON leaves an absent or null center coordinate outside the WGS84
// domain. The centroid calculation already ignores noncontributing rectangles
// and rejects invalid contributing centers without discarding the region.
func (b *directoryBound) UnmarshalJSON(data []byte) error {
	type wireBound directoryBound
	decoded := wireBound{Lat: math.NaN(), Lon: math.NaN()}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*b = directoryBound(decoded)
	return nil
}

// Fetch downloads or revalidates the directory document, returning the entries
// that pass validation. An individual malformed entry is skipped rather than
// failing the whole fetch, so one bad row from upstream cannot block a
// refresh that would otherwise succeed. Fetch never mutates any store; that
// is Sync's job.
func (c *Client) Fetch(ctx context.Context) ([]Region, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, fmt.Errorf("regions: build request for %s: %w", c.url, err)
	}

	cached := c.lastVerified.Load()
	if cached != nil {
		req.Header.Set("If-None-Match", cached.etag)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("regions: fetch %s: %w", c.url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified && cached != nil {
		return c.decode(ctx, cached.body)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("regions: fetch %s: unexpected status %d", c.url, resp.StatusCode)
	}

	// Read at most MaxBytes+1: if the extra byte is present, the body
	// exceeded the cap and we reject it outright rather than parsing a
	// truncated document.
	limited := io.LimitReader(resp.Body, c.opts.MaxBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("regions: read response from %s: %w", c.url, err)
	}
	if int64(len(body)) > c.opts.MaxBytes {
		return nil, fmt.Errorf("regions: response from %s exceeds %d bytes: %w", c.url, c.opts.MaxBytes, ErrResponseTooLarge)
	}

	entries, err := c.decode(ctx, body)
	if err != nil {
		return nil, err
	}
	if etag := resp.Header.Get("ETag"); etag != "" {
		c.lastVerified.Store(&directorySnapshot{etag: etag, body: body})
	} else {
		c.lastVerified.Store(nil)
	}
	return entries, nil
}

func (c *Client) decode(ctx context.Context, body []byte) ([]Region, error) {
	var doc directoryResponse
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("regions: decode response from %s: %w", c.url, err)
	}

	if doc.Code != nil && *doc.Code != http.StatusOK {
		return nil, fmt.Errorf("regions: directory %s returned code %d", c.url, *doc.Code)
	}
	if doc.Data.List == nil {
		return nil, fmt.Errorf("regions: directory %s is missing data.list", c.url)
	}

	if len(doc.Data.List) > c.opts.MaxEntries {
		return nil, fmt.Errorf("regions: response from %s has %d entries, exceeds max %d", c.url, len(doc.Data.List), c.opts.MaxEntries)
	}

	seen := make(map[int64]bool, len(doc.Data.List))
	out := make([]Region, 0, len(doc.Data.List))
	skipped := 0
	for i, raw := range doc.Data.List {
		var e directoryEntry
		if entryErr := json.Unmarshal(raw, &e); entryErr != nil {
			skipped++
			c.logger.DebugContext(ctx, "regions: skipped malformed directory entry",
				slog.Int("index", i),
				slog.String("error", entryErr.Error()),
			)
			continue
		}
		reg, ok := c.validate(e, seen)
		if !ok {
			skipped++
			c.logger.DebugContext(ctx, "regions: skipped invalid directory entry",
				slog.Int("index", i),
				slog.Int64("id", e.ID),
			)
			continue
		}
		out = append(out, reg)
	}
	if skipped > 0 {
		c.logger.WarnContext(ctx, "regions: directory fetch completed with skipped entries",
			slog.Int("kept", len(out)),
			slog.Int("skipped", skipped),
		)
	}
	return out, nil
}

// validate applies the per-entry rules and returns the sanitized Region. An
// entry that fails any rule -- including being a repeat of an id already
// seen earlier in this document -- is reported invalid (ok=false) rather
// than erroring the whole fetch. On success, e.ID is recorded in seen so a
// later duplicate in the same document is rejected.
func (c *Client) validate(e directoryEntry, seen map[int64]bool) (Region, bool) {
	if e.ID < 0 {
		return Region{}, false
	}
	if seen[e.ID] {
		return Region{}, false
	}

	// Strip control, format/bidi, and non-printing runes from the name: it is
	// later printed to an admin's terminal by `sidecar-admin region list`,
	// where C0/C1 escape sequences and bidi overrides are an injection vector.
	name := StripControlChars(e.RegionName)
	if strings.TrimSpace(name) == "" || e.OBABaseURL == "" {
		return Region{}, false
	}

	for _, s := range []string{name, e.OBABaseURL, e.SidecarBaseURL, e.Language} {
		if len(s) > c.opts.MaxFieldLen {
			return Region{}, false
		}
	}
	// obaBaseUrl is where region API keys are sent and sidecarBaseUrl is
	// echoed to the apps in alarm and Live Activity URLs, so both must be
	// absolute http(s) URLs with a host (sidecarBaseUrl may be absent).
	if !httpURL(e.OBABaseURL) || (e.SidecarBaseURL != "" && !httpURL(e.SidecarBaseURL)) {
		return Region{}, false
	}

	seen[e.ID] = true
	return Region{
		ID:             e.ID,
		Name:           name,
		OBABaseURL:     e.OBABaseURL,
		SidecarBaseURL: e.SidecarBaseURL,
		Language:       e.Language,
		Active:         e.Active,
		Centroid:       computeCentroid(e.Bounds),
	}, true
}

// httpURL reports whether s is an absolute http or https URL with a host.
// Plain http and loopback or private hosts are deliberately allowed: local
// development and OBACloud's contract harness serve OBA and the sidecar on
// http://127.0.0.1, and the directory URL itself is operator-chosen
// (SIDECAR_REGIONS_URL), so it is trusted to name the servers it means.
func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

// StripControlChars removes control characters (ASCII C0/DEL and Unicode C1
// such as 8-bit CSI U+009B), format/bidi runes (e.g. U+200E, U+202E), invalid
// UTF-8 bytes, and other non-printing runes from s, leaving printable ASCII
// and non-ASCII text untouched. It guards every string that arrives from
// outside and later reaches an operator's terminal: directory names, and the
// name on a region API key, which a compromised service principal controls and
// which `sidecar-admin key list` prints to the terminal of the operator
// investigating that compromise.
func StripControlChars(s string) string {
	if !strings.ContainsFunc(s, isUnsafeControlRune) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isUnsafeControlRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isUnsafeControlRune(r rune) bool {
	return r == utf8.RuneError || !unicode.IsPrint(r)
}

// computeCentroid reduces a region's bounds rectangles to a single point: the
// area-weighted mean of the rectangle centers (falling back to the unweighted
// mean when every rectangle has zero area).
//
// Longitudes are first unwrapped by ±360° around a circular-mean reference
// meridian so regions spanning the antimeridian (±180°) resolve near the date
// line instead of being pulled across 0° (when opposing weights cancel on the
// unit circle, the reference meridian falls back to 0°). Away from the date
// line, no bound is shifted, preserving exact linear arithmetic. Area
// weighting leaves the result invariant to splitting a rectangle into
// quadrants while avoiding the extremes of a union bounding box or unweighted
// mean.
//
// It returns nil when bounds is empty, any bound has a non-finite weight or
// total weight overflows, or any contributing bound has non-finite or
// out-of-range coordinates (since 0,0 is a real coordinate).
func computeCentroid(bounds []directoryBound) *LatLon {
	if len(bounds) == 0 {
		return nil
	}

	useUnweighted, ok := centroidWeightMode(bounds)
	if !ok {
		return nil
	}
	refLon, totalWeight, ok := circularReferenceLon(bounds, useUnweighted)
	if !ok {
		return nil
	}
	lat, lon := linearWeightedCentroid(bounds, useUnweighted, refLon, totalWeight)
	if !validLatLon(lat, lon) {
		return nil
	}
	return &LatLon{Lat: lat, Lon: lon}
}

func centroidWeightMode(bounds []directoryBound) (useUnweighted, ok bool) {
	var sumWeight float64
	for _, b := range bounds {
		// A negative span is nonsense from upstream; clamp to zero weight
		// rather than letting it subtract area from its neighbours.
		w := boundArea(b)
		if math.IsNaN(w) || math.IsInf(w, 0) {
			return false, false
		}
		sumWeight += w
	}
	if math.IsInf(sumWeight, 0) {
		return false, false
	}
	return sumWeight <= 0, true
}

func circularReferenceLon(bounds []directoryBound, useUnweighted bool) (refLon, totalWeight float64, ok bool) {
	var vecX, vecY float64
	for _, b := range bounds {
		w := effectiveWeight(b, useUnweighted)
		if w == 0 {
			continue
		}
		if !validLatLon(b.Lat, b.Lon) {
			return 0, 0, false
		}
		rad := b.Lon * (math.Pi / 180)
		vecX += w * math.Cos(rad)
		vecY += w * math.Sin(rad)
		totalWeight += w
	}
	if totalWeight <= 0 || math.IsInf(totalWeight, 0) {
		return 0, 0, false
	}
	if math.Hypot(vecX, vecY) > 1e-12*totalWeight {
		return math.Atan2(vecY, vecX) * (180 / math.Pi), totalWeight, true
	}
	return 0, totalWeight, true
}

func linearWeightedCentroid(bounds []directoryBound, useUnweighted bool, refLon, totalWeight float64) (lat, lon float64) {
	var sumLat, sumLon float64
	for _, b := range bounds {
		w := effectiveWeight(b, useUnweighted)
		if w == 0 {
			continue
		}
		sumLat += b.Lat * w
		sumLon += unwrapLonNear(b.Lon, refLon) * w
	}
	return sumLat / totalWeight, wrapLon(sumLon / totalWeight)
}

func validLatLon(lat, lon float64) bool {
	return !math.IsNaN(lat) && !math.IsNaN(lon) &&
		lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

func unwrapLonNear(lon, refLon float64) float64 {
	diff := refLon - lon
	if diff > 180 {
		return lon + 360
	}
	if diff < -180 {
		return lon - 360
	}
	return lon
}

func wrapLon(lon float64) float64 {
	if lon > 180 {
		lon -= 360
	}
	if lon < -180 {
		lon += 360
	}
	if lon == 0 {
		return 0 // avoid returning -0
	}
	return lon
}

func boundArea(b directoryBound) float64 {
	return math.Max(b.LatSpan, 0) * math.Max(b.LonSpan, 0)
}

func effectiveWeight(b directoryBound, useUnweighted bool) float64 {
	if useUnweighted {
		return 1
	}
	return boundArea(b)
}
