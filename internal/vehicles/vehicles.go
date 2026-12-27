// Package vehicles implements the fuzzy vehicle-id search the "find my bus"
// UI calls. The matching rule is a deliberate port of the reference
// implementation's, quirks included; see Filter.
package vehicles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/OneBusAway/sidecar/internal/cache"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
)

const (
	// MinQueryRunes is spec §10: shorter queries return an empty list without
	// touching the upstream, so a search box firing per keystroke cannot
	// trigger a full-fleet scan on the first character.
	MinQueryRunes = 3

	// MaxQueryRunes bounds the cache key. The query cache is keyed by
	// attacker-controlled input on an unauthenticated endpoint, so capping
	// the entry count alone would still permit 4096 megabyte-long keys. No
	// real vehicle id approaches 64 characters.
	MaxQueryRunes = 64

	// MaxResults caps the response. A three-character query against a large
	// numeric fleet can match thousands of vehicles; this is a deliberate
	// divergence from the reference, which returns everything.
	MaxResults = 250
)

// Match is one search result, shaped as the apps expect it.
type Match struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	VehicleID string `json:"vehicle_id"`
}

// Normalize applies the query rules: trim, lowercase, and bounds-check by
// rune count. It reports false when the query must yield an empty result
// without any upstream call.
//
// Rune count, not byte length: the reference is Rails, whose String#length
// counts characters, and two CJK characters are six bytes.
func Normalize(raw string) (string, bool) {
	q := strings.ToLower(strings.TrimSpace(raw))
	n := utf8.RuneCountInString(q)
	if n < MinQueryRunes || n > MaxQueryRunes {
		return "", false
	}
	return q, true
}

// filter selects the fleet entries whose id contains q, preserving fleet
// order and truncating at MaxResults. It also reports whether the result was
// actually truncated -- i.e. at least one further match existed beyond
// MaxResults -- so Search can warn only when truncation really happened. A
// fleet with exactly MaxResults matches and no more is not truncated, and
// warning about it on every such search would be a permanent false alarm.
//
// Only the query has been lowered; the vehicle ids are matched raw. This is
// required by spec §10 and is not an oversight: implementing true
// case-insensitivity would make this server disagree with every shipped
// client on any fleet with uppercase ids.
//
// Unexported: nothing outside this package's own tests calls it. Search is
// the only real caller, and it needs the truncation flag filter alone
// carries.
func filter(fleet []obaapi.Vehicle, q, agencyID string) ([]Match, bool) {
	out := make([]Match, 0, 16)
	for _, v := range fleet {
		if (agencyID != "" && v.AgencyID != agencyID) || !strings.Contains(v.VehicleID, q) {
			continue
		}
		if len(out) == MaxResults {
			return out, true
		}
		out = append(out, Match{ID: v.AgencyID, Name: v.AgencyName, VehicleID: v.VehicleID})
	}
	return out, false
}

// FleetSnapshot holds the vehicles from one successful upstream fetch.
// Cached search results are keyed by the snapshot that produced them.
type FleetSnapshot struct {
	vehicles   []obaapi.Vehicle
	generation uint64
}

// Service answers searches, caching both the region's fleet and each query's
// results. The two caches serve different purposes: the fleet cache stops N
// searches in a region from costing N full-fleet fetches, and the query cache
// stops a search box firing per keystroke from re-filtering the fleet.
type Service struct {
	oba    obaapi.Client
	fleet  *cache.Cache[FleetSnapshot]
	result *cache.Cache[[]Match]
	logger *slog.Logger

	fleetGeneration atomic.Uint64
}

// NewService wires a Service. The caches are constructed by the caller so
// their TTLs, caps, and clock stay configuration rather than constants buried
// here.
func NewService(oba obaapi.Client, fleet *cache.Cache[FleetSnapshot], result *cache.Cache[[]Match], logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{oba: oba, fleet: fleet, result: result, logger: logger}
}

// CacheStats reports the process-local fleet and filtered-query caches.
func (s *Service) CacheStats() (fleet, search cache.Stats) {
	return s.fleet.Stats(), s.result.Stats()
}

// fleetCacheKey includes the upstream config so a rotated key or new base URL misses the cache.
func fleetCacheKey(region regions.Region) string {
	sum := sha256.Sum256([]byte(region.OBABaseURL + "\x00" + region.OBAAPIKey))
	return strconv.FormatInt(region.ID, 10) + "|" + hex.EncodeToString(sum[:8])
}

// Search returns the matches for rawQuery in region, optionally limited to
// one exact agency id. A query that fails Normalize returns an empty slice
// and no error, without any upstream call.
func (s *Service) Search(ctx context.Context, region regions.Region, rawQuery, agencyID string) ([]Match, error) {
	q, ok := Normalize(rawQuery)
	if !ok {
		return []Match{}, nil
	}

	regionKey := fleetCacheKey(region)
	fleet, err := s.fleet.Get(ctx, regionKey, func(ctx context.Context) (FleetSnapshot, error) {
		vehicles, err := s.oba.Fleet(ctx, region)
		if err != nil {
			return FleetSnapshot{}, err
		}
		return FleetSnapshot{vehicles: vehicles, generation: s.fleetGeneration.Add(1)}, nil
	})
	if err != nil {
		return nil, fmt.Errorf("vehicles: fleet for region %d: %w", region.ID, err)
	}

	// Keep filtered result entries separate without expanding the fleet
	// cache or putting a long caller-supplied agency id in a cache key.
	agencyKey := ""
	if agencyID != "" {
		sum := sha256.Sum256([]byte(agencyID))
		agencyKey = hex.EncodeToString(sum[:])
	}
	// A query result from an older fleet must miss even while its own
	// cache entry is fresh. The generation also changes after eviction.
	key := regionKey + "|" + strconv.FormatUint(fleet.generation, 10) + "|" + agencyKey + "|" + q
	return s.result.Get(ctx, key, func(context.Context) ([]Match, error) {
		matches, truncated := filter(fleet.vehicles, q, agencyID)
		if truncated {
			s.logger.Warn("vehicles: results truncated",
				"region_id", region.ID, "cap", MaxResults)
		}
		return matches, nil
	})
}
