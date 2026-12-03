package fletch_test

import (
	"context"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/router/ratelimit"
)

var _ ratelimit.Cache = cache.Cache(nil)

func TestRateLimitCacheStoreOverCacheMemory(t *testing.T) {
	s := ratelimit.NewCacheStore(cache.Memory())
	ctx := context.Background()
	for i := range 3 {
		res, err := s.Allow(ctx, "ip", 2, time.Minute)
		if err != nil || res.Allowed != (i < 2) {
			t.Fatalf("request %d: %+v %v", i, res, err)
		}
	}
}
