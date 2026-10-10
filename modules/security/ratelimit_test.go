package security

import (
	"strconv"
	"testing"
)

func TestLimiterBoundsUniqueBuckets(t *testing.T) {
	t.Parallel()
	if got := NewLimiter(20).maxBuckets; got != 65536 {
		t.Fatalf("default maxBuckets = %d, want 65536", got)
	}
	const maxBuckets = 64
	limiter := newLimiter(20, maxBuckets)
	for i := 0; i <= maxBuckets; i++ {
		allowed := limiter.Allow(strconv.Itoa(i))
		if i < maxBuckets && !allowed {
			t.Fatalf("bucket %d rejected before cap", i)
		}
		if i == maxBuckets && allowed {
			t.Fatalf("bucket %d accepted past cap", i)
		}
	}
	if got := len(limiter.buckets); got != maxBuckets {
		t.Fatalf("unique buckets = %d, want %d", got, maxBuckets)
	}
}
