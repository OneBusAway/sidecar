package httpapi

import (
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/OneBusAway/sidecar/internal/csvsafe"
	"github.com/OneBusAway/sidecar/internal/deliveries"
)

// Push delivery console reads (admin parity contract items 13 and 14).
const (
	// deliverySummaryDefaultWindow and deliverySummaryDefaultStep apply when
	// the caller names no window: the last day in five-minute buckets.
	deliverySummaryDefaultWindow = 24 * time.Hour
	deliverySummaryDefaultStep   = 5 * time.Minute
	// deliverySummaryMaxBuckets bounds one summary's series length.
	deliverySummaryMaxBuckets = 2000
	// deliverySummaryMaxWindow is retention plus a day of slack: a longer
	// window can only describe rows that no longer exist.
	deliverySummaryMaxWindow = deliveries.Retention + 24*time.Hour

	deliveryLogDefaultLimit = 25
	deliveryLogMaxLimit     = 200
)

// pointJSON is one zero-filled series bucket.
type pointJSON struct {
	T     string `json:"t"`
	Count int64  `json:"count"`
}

// throughputPointJSON is a throughput bucket: the contract's t and count,
// plus the delivered/failed split the console's throughput chart draws as
// two series.
type throughputPointJSON struct {
	T         string `json:"t"`
	Count     int64  `json:"count"`
	Delivered int64  `json:"delivered"`
	Failed    int64  `json:"failed"`
}

// deliverySummaryJSON is the GET /push_deliveries/summary body.
type deliverySummaryJSON struct {
	Overview                   deliveries.Overview        `json:"overview"`
	Platforms                  []deliveries.PlatformTotal `json:"platforms"`
	Kinds                      []deliveries.KindTotal     `json:"kinds"`
	Throughput                 []throughputPointJSON      `json:"throughput"`
	PlatformSeries             map[string][]pointJSON     `json:"platform_series"`
	KindSeries                 map[string][]pointJSON     `json:"kind_series"`
	TopFailureReasons          []deliveries.ReasonCount   `json:"top_failure_reasons"`
	LiveActivityFailureReasons []deliveries.ReasonCount   `json:"live_activity_failure_reasons"`
}

// deliveryJSON is one failure-log row. The token appears only as its
// suffix; the feedback hash never leaves the store.
type deliveryJSON struct {
	ID              int64  `json:"id"`
	Kind            string `json:"kind"`
	Platform        string `json:"platform"`
	APNSEnvironment string `json:"apns_environment,omitempty"`
	Status          string `json:"status"`
	ErrorMessage    string `json:"error_message"`
	TokenSuffix     string `json:"token_suffix"`
	AlertPushID     *int64 `json:"alert_push_id"`
	CreatedAt       string `json:"created_at"`
}

// adminDeliveriesHandler serves the push delivery console reads.
type adminDeliveriesHandler struct {
	deps Deps
}

// optionalInstant reads an RFC 3339 query parameter; nil when absent.
func optionalInstant(r *http.Request, name string) (*time.Time, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("%s %q must be RFC 3339 with an explicit offset", name, raw)
	}
	t = t.UTC()
	return &t, nil
}

// summaryWindow resolves since, until and step_seconds, defaulting to the
// last day in five-minute buckets, and bounds the result.
func (h *adminDeliveriesHandler) summaryWindow(r *http.Request) (since, until time.Time, step time.Duration, err error) {
	untilP, err := optionalInstant(r, "until")
	if err != nil {
		return since, until, 0, err
	}
	sinceP, err := optionalInstant(r, "since")
	if err != nil {
		return since, until, 0, err
	}
	until = h.deps.Now().UTC()
	if untilP != nil {
		until = *untilP
	}
	since = until.Add(-deliverySummaryDefaultWindow)
	if sinceP != nil {
		since = *sinceP
	}
	step = deliverySummaryDefaultStep
	if raw := r.URL.Query().Get("step_seconds"); raw != "" {
		// Bounded before the multiplication: a large value would overflow
		// time.Duration (a zero or negative step downstream).
		n, convErr := strconv.ParseInt(raw, 10, 64)
		if convErr != nil || n <= 0 || n > int64(deliverySummaryMaxWindow/time.Second) {
			return since, until, 0, fmt.Errorf("step_seconds must be an integer from 1 to %d", int64(deliverySummaryMaxWindow/time.Second))
		}
		step = time.Duration(n) * time.Second
	}
	switch {
	case !since.Before(until):
		return since, until, 0, errors.New("since must be before until")
	case until.Sub(since) > deliverySummaryMaxWindow:
		return since, until, 0, fmt.Errorf("the window may span at most %d days", int(deliverySummaryMaxWindow.Hours()/24))
	case alignedBuckets(since, until, step) > deliverySummaryMaxBuckets:
		return since, until, 0, fmt.Errorf("step_seconds is too small: the window would have more than %d buckets", deliverySummaryMaxBuckets)
	}
	return since, until, step, nil
}

// alignedBuckets counts the epoch-aligned buckets BuildSummary emits for
// the window -- one more than the window over the step whenever since is
// not on a boundary.
func alignedBuckets(since, until time.Time, step time.Duration) int64 {
	sec := int64(step / time.Second)
	return until.Unix()/sec - since.Unix()/sec + 1
}

// summary handles GET /api/admin/v1/regions/{regionId}/push_deliveries/summary.
func (h *adminDeliveriesHandler) summary(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	since, until, step, err := h.summaryWindow(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	environment, err := deliveryEnvironment(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	in, err := h.deps.Deliveries.SummaryInputs(r.Context(), region.ID, since, until, step, deliveries.MaxReasons, environment)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "delivery summary", err)
		return
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, toDeliverySummaryJSON(deliveries.BuildSummary(in.Counts, in.Reasons, in.LiveReasons, since, until, step)))
}

func toDeliverySummaryJSON(s deliveries.Summary) deliverySummaryJSON {
	series := func(pts []deliveries.Point) []pointJSON {
		out := make([]pointJSON, len(pts))
		for i, p := range pts {
			out[i] = pointJSON{T: formatInstant(p.T), Count: p.Count}
		}
		return out
	}
	out := deliverySummaryJSON{
		Overview: s.Overview, Platforms: s.Platforms, Kinds: s.Kinds,
		Throughput:                 make([]throughputPointJSON, len(s.Throughput)),
		PlatformSeries:             make(map[string][]pointJSON, len(s.PlatformSeries)),
		KindSeries:                 make(map[string][]pointJSON, len(s.KindSeries)),
		TopFailureReasons:          s.TopFailureReasons,
		LiveActivityFailureReasons: s.LiveActivityFailureReasons,
	}
	for i, p := range s.Throughput {
		out.Throughput[i] = throughputPointJSON{T: formatInstant(p.T), Count: p.Count, Delivered: p.Delivered, Failed: p.Failed}
	}
	for k, pts := range s.PlatformSeries {
		out.PlatformSeries[string(k)] = series(pts)
	}
	for k, pts := range s.KindSeries {
		out.KindSeries[string(k)] = series(pts)
	}
	return out
}

func deliveryEnvironment(r *http.Request) (deliveries.APNSEnvironment, error) {
	environment := deliveries.APNSEnvironment(r.URL.Query().Get("apns_environment"))
	switch environment {
	case "", deliveries.APNSProduction, deliveries.APNSSandbox:
		return environment, nil
	default:
		return "", errors.New("apns_environment must be production or sandbox")
	}
}

// deliveryFilter reads the failure log's filters, rejecting unknown values
// rather than silently matching nothing.
func deliveryFilter(r *http.Request, regionID int64) (deliveries.Filter, error) {
	q := r.URL.Query()
	f := deliveries.Filter{RegionID: regionID, Query: q.Get("q")}
	switch status := q.Get("status"); status {
	case "", deliveries.StatusUndelivered, string(deliveries.StatusSubmitted), string(deliveries.StatusFailed), string(deliveries.StatusErrored):
		f.Status = status
	default:
		return f, fmt.Errorf("status must be undelivered, submitted, failed or errored")
	}
	if p := q.Get("platform"); p != "" {
		f.Platform = deliveries.Platform(p)
		if f.Platform != deliveries.PlatformIOS && f.Platform != deliveries.PlatformAndroid && f.Platform != deliveries.PlatformUnknown {
			return f, fmt.Errorf("platform must be ios, android or unknown")
		}
	}
	if k := q.Get("kind"); k != "" {
		f.Kind = deliveries.Kind(k)
		known := false
		for _, kind := range deliveries.Kinds {
			known = known || kind == f.Kind
		}
		if !known {
			return f, fmt.Errorf("kind must be alarm, live_activity_update, live_activity_end or alert")
		}
	}
	var err error
	if f.APNSEnvironment, err = deliveryEnvironment(r); err != nil {
		return f, err
	}
	if f.Since, err = optionalInstant(r, "since"); err != nil {
		return f, err
	}
	if f.Until, err = optionalInstant(r, "until"); err != nil {
		return f, err
	}
	return f, nil
}

// list handles GET /api/admin/v1/regions/{regionId}/push_deliveries: the
// failure log, newest first, offset-paged, with X-Total-Count.
func (h *adminDeliveriesHandler) list(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	limit, offset, err := offsetPage(r, deliveryLogDefaultLimit, deliveryLogMaxLimit)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	f, err := deliveryFilter(r, region.ID)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	rows, total, err := h.deps.Deliveries.ListWithCount(r.Context(), f, limit, offset)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "list deliveries", err)
		return
	}
	out := make([]deliveryJSON, 0, len(rows))
	for _, row := range rows {
		out = append(out, deliveryJSON{
			ID: row.ID, Kind: string(row.Kind), Platform: string(row.Platform), Status: string(row.Status),
			ErrorMessage: row.ErrorMessage, TokenSuffix: row.TokenSuffix, AlertPushID: row.AlertPushID,
			CreatedAt: formatInstant(row.CreatedAt), APNSEnvironment: string(row.APNSEnvironment),
		})
	}
	setTotalCount(w, total)
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

func (h *adminDeliveriesHandler) csv(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	f, err := deliveryFilter(r, region.ID)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	// The first page loads before headers commit, so a store failure can
	// still return a JSON error. Every page uses the same read snapshot.
	writer := csv.NewWriter(w)
	var started bool
	err = h.deps.Deliveries.ExportSnapshot(r.Context(), f, deliveryLogMaxLimit, func(rows []deliveries.Row) error {
		if !started {
			writeCSVHeaders(w, fmt.Sprintf("push-deliveries-%d.csv", region.ID))
			started = true
			if writeErr := writer.Write([]string{"id", "kind", "platform", "status", "error_message", "token_suffix", "alert_push_id", "created_at"}); writeErr != nil {
				return writeErr
			}
		}
		return writeDeliveryCSVPage(writer, rows)
	})
	if err != nil {
		if !started {
			serverErrorJSON(r.Context(), w, h.deps.Logger, "export deliveries", err)
			return
		}
		h.deps.Logger.Warn("httpapi: write push deliveries csv", "err", err)
	}
}

func writeDeliveryCSVPage(writer *csv.Writer, rows []deliveries.Row) error {
	for _, row := range rows {
		pushID := ""
		if row.AlertPushID != nil {
			pushID = strconv.FormatInt(*row.AlertPushID, 10)
		}
		if err := writer.Write([]string{
			strconv.FormatInt(row.ID, 10), string(row.Kind), string(row.Platform), string(row.Status),
			csvsafe.Cell(row.ErrorMessage), csvsafe.Cell(row.TokenSuffix), pushID, formatInstant(row.CreatedAt),
		}); err != nil {
			return err
		}
	}
	writer.Flush()
	return writer.Error()
}
