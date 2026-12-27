// Package gateway probes the sidecar's gorush push gateway once a minute and
// keeps 48 hours of results, so the admin API can report whether pushes can
// go out at all (admin parity contract item 15). It is the sidecar's
// counterpart of OBACloud's Dashboards::PushGateway, which read the same
// facts -- up, uptime, busy workers -- from a Prometheus scrape of gorush.
//
// The counters gorush reports (per-platform successes and errors) are
// process-wide: they cover every region this sidecar serves, so they are
// shared-infrastructure numbers, not any one region's.
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/OneBusAway/sidecar/internal/httpx"
)

// Interval is how often the prober runs; Retention is how long results are
// kept (uptime_24h needs a day; two give slack across a handover).
const (
	Interval  = time.Minute
	Retention = 48 * time.Hour
)

// probeTimeout bounds each request to gorush: a hung gateway is down.
const probeTimeout = 5 * time.Second

// maxStatsBody caps how much of /api/stat/app is read.
const maxStatsBody = 64 << 10

// Stats is what gorush's /api/stat/app reported. QueueUsage is nil on a
// gorush that does not report it.
type Stats struct {
	BusyWorkers    int64
	QueueUsage     *int64
	IOSSuccess     int64
	IOSError       int64
	AndroidSuccess int64
	AndroidError   int64
}

// Probe is one check. Up is gorush's /healthz answering 200; Stats is nil
// when /api/stat/app could not be read.
type Probe struct {
	CheckedAt time.Time
	Up        bool
	Stats     *Stats
}

// AvailabilityBucket counts observed probe outcomes within one interval.
type AvailabilityBucket struct {
	Index int64
	Up    int64
	Total int64
}

// Repository stores probe results. Implementations are safe for concurrent
// use.
type Repository interface {
	RecordProbe(ctx context.Context, p Probe) error
	// LatestProbe returns the newest probe at or before through; false when there is none.
	LatestProbe(ctx context.Context, through time.Time) (Probe, bool, error)
	// Uptime counts the probes from since through the specified end time, inclusive, and how many were up.
	Uptime(ctx context.Context, since, through time.Time) (up, total int64, err error)
	// Availability counts the probes in [since, until), grouped into intervals
	// of step seconds starting at since's Unix second. Empty intervals are omitted.
	Availability(ctx context.Context, since, until time.Time, step time.Duration) ([]AvailabilityBucket, error)
	// PruneProbes deletes probes before cutoff.
	PruneProbes(ctx context.Context, cutoff time.Time) (int64, error)
}

// Prober checks one gorush instance.
type Prober struct {
	healthURL string
	statsURL  string
	http      *http.Client
	repo      Repository
	now       func() time.Time
	logger    *slog.Logger
}

// NewProber builds a Prober for the gorush at baseURL (the same value the
// push sender uses: a bare host:port is taken as http://). A nil client
// defaults to http.DefaultClient; either way a copy with probeTimeout and no
// redirects is used.
func NewProber(baseURL string, client *http.Client, repo Repository, now func() time.Time, logger *slog.Logger) *Prober {
	if client == nil {
		client = http.DefaultClient
	}
	c := httpx.NoRedirectClient(client)
	c.Timeout = probeTimeout
	base := strings.TrimRight(baseURL, "/")
	if !strings.Contains(base, "://") {
		// gorush is reached over Render's private network, which has no TLS.
		base = (&url.URL{Scheme: "http", Host: base}).String()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Prober{
		healthURL: base + "/healthz", statsURL: base + "/api/stat/app",
		http: c, repo: repo, now: now, logger: logger,
	}
}

// RunOnce probes gorush, records the result and prunes old probes. Every
// failure is logged; nothing is returned, since the next tick tries again.
func (p *Prober) RunOnce(ctx context.Context) {
	probe := Probe{CheckedAt: p.now().UTC(), Up: p.healthy(ctx)}
	if stats, err := p.stats(ctx); err == nil {
		probe.Stats = &stats
	} else {
		p.logger.Debug("gateway: stats unavailable", "err", err)
	}
	if err := p.repo.RecordProbe(ctx, probe); err != nil {
		p.logger.Warn("gateway: record probe", "err", err)
	}
	if _, err := p.repo.PruneProbes(ctx, probe.CheckedAt.Add(-Retention)); err != nil {
		p.logger.Warn("gateway: prune probes", "err", err)
	}
}

func (p *Prober) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return p.http.Do(req)
}

func (p *Prober) healthy(ctx context.Context) bool {
	resp, err := p.get(ctx, p.healthURL)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxStatsBody)) //nolint:errcheck // drained for connection reuse only
	return resp.StatusCode == http.StatusOK
}

// appStats is the subset of gorush's /api/stat/app this package reads.
type appStats struct {
	BusyWorkers int64  `json:"busy_workers"`
	QueueUsage  *int64 `json:"queue_usage"`
	IOS         struct {
		PushSuccess int64 `json:"push_success"`
		PushError   int64 `json:"push_error"`
	} `json:"ios"`
	Android struct {
		PushSuccess int64 `json:"push_success"`
		PushError   int64 `json:"push_error"`
	} `json:"android"`
}

func (p *Prober) stats(ctx context.Context) (Stats, error) {
	resp, err := p.get(ctx, p.statsURL)
	if err != nil {
		return Stats{}, fmt.Errorf("gateway: stats request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Stats{}, fmt.Errorf("gateway: stats returned status %d", resp.StatusCode)
	}
	var s appStats
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxStatsBody)).Decode(&s); err != nil {
		return Stats{}, fmt.Errorf("gateway: decode stats: %w", err)
	}
	return Stats{
		BusyWorkers: s.BusyWorkers, QueueUsage: s.QueueUsage,
		IOSSuccess: s.IOS.PushSuccess, IOSError: s.IOS.PushError,
		AndroidSuccess: s.Android.PushSuccess, AndroidError: s.Android.PushError,
	}, nil
}
