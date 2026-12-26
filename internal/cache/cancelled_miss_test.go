package cache_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OneBusAway/sidecar/internal/cache"
)

func TestCancelledMissDoesNotStartFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := cache.New[int](time.Minute, 8, time.Second, time.Now)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		var calls int
		fetch := func(context.Context) (int, error) {
			calls++
			return 7, nil
		}
		if _, err := c.Get(ctx, "vehicle", fetch); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled miss error = %v, want context.Canceled", err)
		}
		synctest.Wait()
		if calls != 0 || c.Len() != 0 {
			t.Fatalf("cancelled miss started %d fetches and stored %d items", calls, c.Len())
		}
		if got, err := c.Get(t.Context(), "vehicle", fetch); err != nil || got != 7 {
			t.Fatalf("live miss: got %d, %v, want 7, nil", got, err)
		}
	})
}
