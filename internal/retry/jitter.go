package retry

import (
	"math/rand/v2"
	"time"
)

// WithJitter adds up to ten percent, bounded by two seconds and the delay cap.
func WithJitter(delay, ceiling time.Duration) time.Duration {
	spread := min(delay/10, 2*time.Second, ceiling-delay)
	if spread <= 0 {
		return delay
	}
	return delay + time.Duration(rand.Int64N(int64(spread))) + 1
}
