// Package weather proxies a weather provider into the normalized shape the
// apps render on the stop screen. The response vocabulary is Dark Sky's,
// which the apps were built against; provider values pass through rather than
// being remapped.
package weather

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/OneBusAway/sidecar/internal/cache"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// Conditions is one forecast point, current or hourly.
type Conditions struct {
	Icon                 string  `json:"icon"`
	Summary              string  `json:"summary"`
	Temperature          float64 `json:"temperature"`
	TemperatureFeelsLike float64 `json:"temperature_feels_like"`
	PrecipPerHour        float64 `json:"precip_per_hour"`
	PrecipProbability    float64 `json:"precip_probability"`
	WindSpeed            float64 `json:"wind_speed"`
	Time                 int64   `json:"time"`
}

// Snapshot is everything a provider supplies for one coordinate. It carries
// no region identity: the region-specific envelope is assembled per request,
// so a renamed region is correct immediately and two regions sharing a
// centroid share one upstream call.
type Snapshot struct {
	Units        string
	TodaySummary string
	Current      Conditions
	Hourly       []Conditions

	// RetrievedAt is stamped when the provider call returned, and travels
	// with the cached value rather than being recomputed on a cache hit --
	// its whole purpose is to let a client see the data is 29 minutes old.
	RetrievedAt time.Time
}

// Provider fetches current conditions for a coordinate.
type Provider interface {
	Fetch(ctx context.Context, at regions.LatLon) (Snapshot, error)
}

const (
	// DefaultUnits is the imperial forecast used when the client omits units.
	DefaultUnits = "us"
	// MetricUnits requests the provider's SI forecast.
	MetricUnits = "si"
)

type unitsProvider interface {
	FetchWithUnits(ctx context.Context, at regions.LatLon, units string) (Snapshot, error)
}

// Service caches provider snapshots by coordinate and unit system. Regions
// that share a centroid can reuse each other's forecast in the same units.
type Service struct {
	provider Provider
	cache    *cache.Cache[Snapshot]
}

// NewService wires a Service. A nil provider means no key was configured, and
// Snapshot then reports ErrNoProvider without any network call.
//
// No logger is taken, unlike vehicles.NewService: that Service logs a
// truncation warning of its own, whereas every condition Snapshot can return
// here is fully described by its returned error, so every caller logs it
// themselves.
func NewService(provider Provider, c *cache.Cache[Snapshot]) *Service {
	return &Service{provider: provider, cache: c}
}

// CacheStats reports the configured weather provider's process-local cache.
func (s *Service) CacheStats() (cache.Stats, bool) {
	if s.provider == nil {
		return cache.Stats{}, false
	}
	return s.cache.Stats(), true
}

// ErrNoProvider means the process has no weather provider key configured.
var ErrNoProvider = errors.New("weather: no provider configured")

// ErrUnsupportedUnits means the provider cannot produce the requested units.
var ErrUnsupportedUnits = errors.New("weather: unit system unavailable")

// Snapshot returns cached conditions in the default units.
func (s *Service) Snapshot(ctx context.Context, at regions.LatLon) (Snapshot, error) {
	return s.SnapshotWithUnits(ctx, at, DefaultUnits)
}

// SnapshotWithUnits returns cached conditions in the requested units.
func (s *Service) SnapshotWithUnits(ctx context.Context, at regions.LatLon, units string) (Snapshot, error) {
	if s.provider == nil {
		return Snapshot{}, ErrNoProvider
	}
	fetch := s.provider.Fetch
	if units != DefaultUnits {
		provider, ok := s.provider.(unitsProvider)
		if !ok || units != MetricUnits {
			return Snapshot{}, ErrUnsupportedUnits
		}
		fetch = func(ctx context.Context, at regions.LatLon) (Snapshot, error) {
			return provider.FetchWithUnits(ctx, at, units)
		}
	}
	// Four decimal places share one forecast for nearby coordinates.
	key := strconv.FormatFloat(at.Lat, 'f', 4, 64) + "," + strconv.FormatFloat(at.Lon, 'f', 4, 64) + "/" + units
	return s.cache.Get(ctx, key, func(ctx context.Context) (Snapshot, error) {
		return fetch(ctx, at)
	})
}
