package cache

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStatsDistinguishCacheHitsFromFetches(t *testing.T) {
	clk := newClock()
	c := New[int](time.Minute, 4, time.Second, clk.Now).RememberFailures(time.Second)
	failing := errors.New("provider unavailable")
	get := func(key string, err error) {
		t.Helper()
		if _, got := c.Get(context.Background(), key, func(context.Context) (int, error) { return 42, err }); !errors.Is(got, err) {
			t.Fatalf("Get %q: %v, want %v", key, got, err)
		}
	}
	get("success", nil)
	get("success", nil)
	get("failure", failing)
	get("failure", failing)

	want := Stats{Capacity: 4, LiveValues: 1, LiveFailures: 1, ValueHits: 1, FailureHits: 1, FetchSuccesses: 1, FetchFailures: 1}
	if got := c.Stats(); got != want {
		t.Errorf("stats = %+v, want %+v", got, want)
	}
	clk.Advance(time.Second)
	want.LiveFailures = 0
	want.ExpiredEntries = 1
	if got := c.Stats(); got != want || c.Len() != 2 {
		t.Errorf("at expiry stats = %+v, len = %d, want %+v and no eviction", got, c.Len(), want)
	}
	get("failure", nil)
	want.LiveValues = 2
	want.ExpiredEntries = 0
	want.FetchSuccesses = 2
	if got := c.Stats(); got != want {
		t.Errorf("after recovery stats = %+v, want %+v", got, want)
	}
}
