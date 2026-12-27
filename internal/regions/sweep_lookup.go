package regions

import (
	"context"
	"sync"
)

// SweepLookup shares each region lookup, including errors, across workers
// in one sweep. Database calls for different regions can run independently.
func SweepLookup(ctx context.Context, repo Repository) func(int64) (Region, error) {
	var mu sync.Mutex
	lookups := make(map[int64]func() (Region, error))
	return func(id int64) (Region, error) {
		if err := ctx.Err(); err != nil {
			return Region{}, err
		}
		mu.Lock()
		lookup, ok := lookups[id]
		if !ok {
			lookup = sync.OnceValues(func() (Region, error) { return repo.Get(ctx, id) })
			lookups[id] = lookup
		}
		mu.Unlock()
		return lookup()
	}
}
