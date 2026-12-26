package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/OneBusAway/sidecar/internal/gateway"
)

// gatewayStaleAfter is how old the latest probe may be before its "up" no
// longer says anything about now: the prober runs every minute, so five
// minutes of silence means it stopped (no lease holder, or no transport),
// and the gateway's state is unknown rather than whatever it last was.
const gatewayStaleAfter = 5 * time.Minute

// gatewayTotalsJSON is gorush's process-wide per-platform counters. They
// cover every region this sidecar serves, so only an operator or the service
// principal sees them; a region key gets null.
type gatewayTotalsJSON struct {
	IOSSuccess     int64 `json:"ios_success"`
	IOSError       int64 `json:"ios_error"`
	AndroidSuccess int64 `json:"android_success"`
	AndroidError   int64 `json:"android_error"`
}

// gatewayJSON is the GET /api/admin/v1/gateway body. Every field is null
// when unknown: no probe yet, a stale probe (up, busy_workers, queue_usage
// and totals), stats gorush did not report, or no probes in the last day
// (uptime_24h).
type gatewayJSON struct {
	Up          *bool              `json:"up"`
	CheckedAt   *string            `json:"checked_at"`
	Uptime24h   *float64           `json:"uptime_24h"`
	BusyWorkers *int64             `json:"busy_workers"`
	QueueUsage  *int64             `json:"queue_usage"`
	Totals      *gatewayTotalsJSON `json:"totals"`
}

// adminGatewayHandler serves the push gateway's health.
type adminGatewayHandler struct {
	deps Deps
}

// get handles GET /api/admin/v1/gateway.
func (h *adminGatewayHandler) get(w http.ResponseWriter, r *http.Request) {
	now := h.deps.Now()
	var out gatewayJSON
	probe, ok, err := h.deps.Gateway.LatestProbe(r.Context(), now)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "latest gateway probe", err)
		return
	}
	up, total, err := h.deps.Gateway.Uptime(r.Context(), now.Add(-24*time.Hour), now)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "gateway uptime", err)
		return
	}
	if total > 0 {
		rate := float64(up) / float64(total)
		out.Uptime24h = &rate
	}
	if ok {
		checked := formatInstant(probe.CheckedAt)
		out.CheckedAt = &checked
		if now.Sub(probe.CheckedAt) <= gatewayStaleAfter {
			fillLiveProbe(&out, probe)
		}
	}
	// The totals sum every region this server pushes for: a region key
	// reads the gateway's health, never other regions' volume.
	if p, authed := principalFrom(r.Context()); !authed || p.kind == principalRegionKey {
		out.Totals = nil
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}

type gatewayHistoryPoint struct {
	T      string   `json:"t"`
	Probes int64    `json:"probes"`
	Uptime *float64 `json:"uptime"`
}

type gatewayHistoryJSON struct {
	Since       string                `json:"since"`
	Until       string                `json:"until"`
	StepSeconds int64                 `json:"step_seconds"`
	Buckets     []gatewayHistoryPoint `json:"buckets"`
}

func gatewayHistoryWindow(r *http.Request, now time.Time) (since, until time.Time, err error) {
	start, err := optionalInstant(r, "since")
	if err != nil {
		return since, until, err
	}
	end, err := optionalInstant(r, "until")
	if err != nil {
		return since, until, err
	}
	until = now.UTC()
	if end != nil {
		until = *end
	}
	since = until.Add(-24 * time.Hour)
	if start != nil {
		since = *start
	}
	switch {
	case until.After(now):
		return since, until, errors.New("until must be at or before the current time")
	case !since.Before(until):
		return since, until, errors.New("since must be before until")
	case until.Sub(since) > gateway.Retention:
		return since, until, errors.New("gateway history may span at most 48 hours")
	}
	return since, until, nil
}

func gatewayHistoryStep(r *http.Request) (time.Duration, error) {
	raw := r.URL.Query().Get("step_seconds")
	if raw == "" {
		return 5 * time.Minute, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	minSeconds, maxSeconds := int64(gateway.Interval/time.Second), int64(gateway.Retention/time.Second)
	if err != nil || n < minSeconds || n > maxSeconds {
		return 0, fmt.Errorf("step_seconds must be an integer from %d to %d", minSeconds, maxSeconds)
	}
	return time.Duration(n) * time.Second, nil
}

// history handles GET /api/admin/v1/gateway/history.
func (h *adminGatewayHandler) history(w http.ResponseWriter, r *http.Request) {
	since, until, err := gatewayHistoryWindow(r, h.deps.Now())
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	step, err := gatewayHistoryStep(r)
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	observed, err := h.deps.Gateway.Availability(r.Context(), since, until, step)
	if err != nil {
		serverErrorJSON(r.Context(), w, h.deps.Logger, "gateway availability history", err)
		return
	}
	start := since.Truncate(time.Second)
	points := make([]gatewayHistoryPoint, 0, int(until.Sub(start)/step)+1)
	for tick := start; tick.Before(until); tick = tick.Add(step) {
		points = append(points, gatewayHistoryPoint{T: formatInstant(tick)})
	}
	for _, bucket := range observed {
		rate := float64(bucket.Up) / float64(bucket.Total)
		points[bucket.Index].Probes = bucket.Total
		points[bucket.Index].Uptime = &rate
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, gatewayHistoryJSON{
		Since: since.Format(time.RFC3339Nano), Until: until.Format(time.RFC3339Nano),
		StepSeconds: int64(step / time.Second), Buckets: points,
	})
}

// fillLiveProbe copies a fresh probe's facts into the response.
func fillLiveProbe(out *gatewayJSON, probe gateway.Probe) {
	isUp := probe.Up
	out.Up = &isUp
	if s := probe.Stats; s != nil {
		busy, queue := s.BusyWorkers, s.QueueUsage
		out.BusyWorkers, out.QueueUsage = &busy, &queue
		out.Totals = &gatewayTotalsJSON{
			IOSSuccess: s.IOSSuccess, IOSError: s.IOSError,
			AndroidSuccess: s.AndroidSuccess, AndroidError: s.AndroidError,
		}
	}
}
