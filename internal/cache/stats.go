package cache

import "sync/atomic"

// Stats describes this process's cache without exposing cached keys or
// values. Hits count requests answered directly by live cache entries.
// Fetches count completed shared loads, once per load instead of per waiter.
type Stats struct {
	Capacity       int    `json:"capacity"`
	LiveValues     int    `json:"live_values"`
	LiveFailures   int    `json:"live_failures"`
	ExpiredEntries int    `json:"expired_entries"`
	ValueHits      uint64 `json:"value_hits"`
	FailureHits    uint64 `json:"failure_hits"`
	FetchSuccesses uint64 `json:"fetch_successes"`
	FetchFailures  uint64 `json:"fetch_failures"`
}

type statsCounters struct {
	valueHits      atomic.Uint64
	failureHits    atomic.Uint64
	fetchSuccesses atomic.Uint64
	fetchFailures  atomic.Uint64
}

// Stats observes occupied slots and completed cache activity without making
// an upstream request or removing entries.
func (c *Cache[V]) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	snapshot := Stats{
		Capacity:       c.maxEntries,
		ValueHits:      c.stats.valueHits.Load(),
		FailureHits:    c.stats.failureHits.Load(),
		FetchSuccesses: c.stats.fetchSuccesses.Load(),
		FetchFailures:  c.stats.fetchFailures.Load(),
	}
	for el := c.order.Front(); el != nil; el = el.Next() {
		e, ok := el.Value.(*entry[V])
		if !ok {
			continue
		}
		switch {
		case !now.Before(e.expires):
			snapshot.ExpiredEntries++
		case e.err != nil:
			snapshot.LiveFailures++
		default:
			snapshot.LiveValues++
		}
	}
	return snapshot
}
