// Package cache memoizes one value per key for a fixed TTL, collapsing
// concurrent misses into a single fetch. It exists so that N riders searching
// the same stop, or N instances of the same keystroke, cost one upstream call
// rather than N.
//
// It reads no clock of its own: the design bans time.Now outside cmd/, and a
// cache whose expiry cannot be advanced by a test is a cache with untestable
// expiry.
package cache

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// errUnexpectedType is returned if a value pulled out of singleflight or the
// entry list didn't have the type Get was instantiated with. A *Cache[V]
// only ever stores V, so this should be unreachable -- but handing back a
// silent zero value on a broken invariant would be worse than an error.
var errUnexpectedType = errors.New("cache: value has unexpected type")

// ErrRecentFailure marks an error replayed from a remembered failure rather
// than produced by a fetch: no upstream call was made for this Get. Only a
// cache built with RememberFailures returns it. The original failure is
// wrapped alongside, so errors.Is still matches whatever the fetch returned.
var ErrRecentFailure = errors.New("cache: not retrying yet after a recent failure")

// Cache memoizes one value per key for a fixed TTL. It is safe for concurrent
// use.
//
// There is deliberately no Set. A caller that could Set could store a value
// whose age the cache never measured, and the entire contract here is "this
// value is at most ttl old".
type Cache[V any] struct {
	ttl        time.Duration
	maxEntries int
	budget     time.Duration
	now        func() time.Time
	// failureTTL is how long a failed fetch is remembered; zero (the
	// default) means failures are never remembered. See RememberFailures.
	failureTTL time.Duration

	group singleflight.Group
	stats statsCounters

	mu    sync.Mutex
	items map[string]*list.Element
	// order is oldest-first, so eviction reads from the front.
	order *list.List
}

// entry is one remembered outcome: a value, or (err != nil) a failure,
// already wrapped in ErrRecentFailure, held for the failure TTL. Failures
// share the list and the cap with values so that remembering them cannot grow
// the cache past maxEntries.
type entry[V any] struct {
	key     string
	value   V
	err     error
	expires time.Time
}

// New builds a cache holding at most maxEntries values, each valid for ttl.
// budget bounds a single fetch; see Get.
func New[V any](ttl time.Duration, maxEntries int, budget time.Duration, now func() time.Time) *Cache[V] {
	if maxEntries < 1 {
		maxEntries = 1
	}
	return &Cache[V]{
		ttl:        ttl,
		maxEntries: maxEntries,
		budget:     budget,
		now:        now,
		items:      make(map[string]*list.Element, maxEntries),
		order:      list.New(),
	}
}

// RememberFailures makes the cache hold a failed fetch for d: until d has
// passed, Get for that key returns the failure wrapped in ErrRecentFailure
// without calling fetch, so a down or rate-limiting upstream is not retried
// by every caller. It returns c so it can be chained onto New, and must be
// called before the cache is shared between goroutines.
//
// d should be short: it is also how long callers keep failing after the
// upstream has recovered, which is why failures never last the full ttl.
func (c *Cache[V]) RememberFailures(d time.Duration) *Cache[V] {
	c.failureTTL = d
	return c
}

// Get returns the cached value for key, or calls fetch and stores the result.
//
// Concurrent Gets for the same key while a fetch is in flight share that one
// fetch. Errors are returned to every waiter and, by default, are never
// cached: caching a failure for the full ttl would turn a brief upstream blip
// into an outage that long. RememberFailures opts in to a separate, short
// hold.
//
// Context handling is the subtle part, because two requirements pull against
// each other. A caller whose request is cancelled must stop waiting; the
// shared fetch must not die with that caller, since other waiters still need
// its result. So the fetch runs on a context detached from every caller
// (context.WithoutCancel) carrying a fresh budget measured from fetch start,
// while Get itself selects on the caller's ctx.Done(). That also forces
// DoChan rather than Do -- Do blocks uninterruptibly, so a cancelled caller
// could not stop waiting at all. WithoutCancel also carries forward whatever
// request-scoped values live on the context of whichever caller happened to
// win the race to start the shared fetch; that's deliberate -- there is no
// single "right" caller to attribute a shared fetch to, and the alternative
// (no values at all) is no more correct.
func (c *Cache[V]) Get(ctx context.Context, key string, fetch func(context.Context) (V, error)) (V, error) {
	if v, ok, err := c.lookup(key); ok {
		if err != nil {
			c.stats.failureHits.Add(1)
		} else {
			c.stats.valueHits.Add(1)
		}
		return v, err
	}
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}

	ch := c.group.DoChan(key, func() (any, error) {
		// A caller can lose the race between missing in the lookup above and
		// registering here: by the time it reaches DoChan, a different
		// in-flight call for this key may already have finished and been
		// stored. Re-checking here -- rather than papering over the gap with
		// a sleep in the caller -- turns "usually one upstream call" into
		// "always one," because a late arrival now costs a mutex lock
		// instead of a second fetch.
		if v, ok, err := c.lookup(key); ok {
			return v, err
		}

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.budget)
		defer cancel()

		v, err := fetch(fetchCtx)
		if err != nil {
			c.stats.fetchFailures.Add(1)
			// The waiters on this fetch get the failure itself; only later
			// Gets get the ErrRecentFailure replay.
			// The zero value is stored, not whatever fetch returned beside
			// its error, so a replay never hands back a partial value.
			if c.failureTTL > 0 {
				var zero V
				c.store(key, zero, fmt.Errorf("%w: %w", ErrRecentFailure, err))
			}
			return nil, err
		}
		c.store(key, v, nil)
		c.stats.fetchSuccesses.Add(1)
		return v, nil
	})

	var zero V
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return zero, res.Err
		}
		v, ok := res.Val.(V)
		if !ok {
			return zero, errUnexpectedType
		}
		return v, nil
	}
}

// Len reports how many entries are held. It exists for tests asserting the
// entry cap.
func (c *Cache[V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// lookup reports the live entry for key. The bool is false on a miss; on a hit
// exactly one of the value and the error is meaningful, the error being a
// remembered failure already wrapped in ErrRecentFailure.
func (c *Cache[V]) lookup(key string) (V, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var zero V
	el, ok := c.items[key]
	if !ok {
		return zero, false, nil
	}
	e, ok := el.Value.(*entry[V])
	if !ok {
		// A broken invariant, not a miss: without removing it, every future
		// lookup would re-hit this same non-*entry[V] element forever.
		c.removeLocked(el)
		return zero, false, nil
	}
	if !c.now().Before(e.expires) {
		c.removeLocked(el)
		return zero, false, nil
	}
	return e.value, true, e.err
}

// store records one fetch outcome for key: v for the ttl when err is nil,
// else the failure for the failure TTL.
func (c *Cache[V]) store(key string, v V, err error) {
	ttl := c.ttl
	if err != nil {
		ttl = c.failureTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.items[key]; ok {
		c.removeLocked(el)
	}
	c.evictLocked()
	c.items[key] = c.order.PushBack(&entry[V]{
		key:     key,
		value:   v,
		err:     err,
		expires: c.now().Add(ttl),
	})
}

// evictLocked makes room for one insert by dropping the oldest entry.
//
// Oldest-first is also expired-first for values: they share one cache-wide
// ttl and store stamps expiry off a non-decreasing clock, so insertion order
// and expiry order are the same sequence, and a second pass hunting for
// expired values would never find one this loop had not already reached.
//
// Remembered failures (RememberFailures) break that equivalence, since they
// expire sooner than values stored before them: a full cache can evict a
// live value while an expired failure sits further back. That costs one
// refetch and nothing else -- lookup never serves an expired entry -- and a
// failure is at most one entry per key, so it is accepted here rather than
// paid for with an expiry scan on every insert.
func (c *Cache[V]) evictLocked() {
	for c.order.Len() >= c.maxEntries {
		front := c.order.Front()
		if front == nil {
			return
		}
		c.removeLocked(front)
	}
}

func (c *Cache[V]) removeLocked(el *list.Element) {
	if e, ok := el.Value.(*entry[V]); ok {
		delete(c.items, e.key)
	}
	c.order.Remove(el)
}
