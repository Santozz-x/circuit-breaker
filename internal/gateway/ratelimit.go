package gateway

import (
	"math"
	"sync"
	"time"
)

// DefaultRatePerMinute is the per-agent limit when the configuration says nothing.
const DefaultRatePerMinute = 60

// limiter is a token bucket per agent. It protects the Coingecko quota (which
// is shared by all agents) and the time of the global decision lock: a faulty
// or malicious agent cannot exhaust the quota of the others. Only authenticated
// agents get here, so the map has at most one bucket per registered agent.
type limiter struct {
	mu      sync.Mutex
	perMin  float64
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(perMinute int) *limiter {
	if perMinute <= 0 {
		perMinute = DefaultRatePerMinute
	}
	return &limiter{perMin: float64(perMinute), buckets: map[string]*bucket{}}
}

// allow spends a token. If there is none, it returns how long until the next one.
func (l *limiter) allow(agent string, now time.Time) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[agent]
	if b == nil {
		b = &bucket{tokens: l.perMin, last: now}
		l.buckets[agent] = b
	}
	if el := now.Sub(b.last); el > 0 {
		b.tokens = math.Min(l.perMin, b.tokens+el.Seconds()*l.perMin/60)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	need := (1 - b.tokens) * 60 / l.perMin // seconds until there is a token
	return false, time.Duration(math.Ceil(need)) * time.Second
}
