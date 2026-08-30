package desk

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// limiter is a small per-client token bucket. It is not a defence against a
// determined attacker — that belongs in the reverse proxy — but it stops one
// script from filling the ledger with junk orders or hammering the public
// Neutaro endpoints with lookups on the desk's behalf.
type limiter struct {
	mu       sync.Mutex
	buckets  map[string]*bucket
	rate     time.Duration // time to earn one token
	burst    int
	lastSwep time.Time
}

type bucket struct {
	tokens float64
	seen   time.Time
}

// newLimiter allows burst requests immediately, then one per interval.
func newLimiter(burst int, interval time.Duration) *limiter {
	return &limiter{buckets: map[string]*bucket{}, rate: interval, burst: burst, lastSwep: time.Now()}
}

// allow consumes a token for key, reporting whether the request may proceed.
func (l *limiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Periodically drop buckets nobody has touched, so a long-running desk does
	// not accumulate an entry per IP that ever visited.
	if now.Sub(l.lastSwep) > 10*time.Minute {
		for k, b := range l.buckets {
			if now.Sub(b.seen) > 30*time.Minute {
				delete(l.buckets, k)
			}
		}
		l.lastSwep = now
	}

	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: float64(l.burst), seen: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.seen).Seconds() / l.rate.Seconds()
	if b.tokens > float64(l.burst) {
		b.tokens = float64(l.burst)
	}
	b.seen = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// clientKey identifies the caller for rate limiting. X-Forwarded-For is only
// consulted when the operator has declared that the desk sits behind a proxy
// they control; otherwise the header is trivially forged and using it would
// hand every client an unlimited supply of identities.
func clientKey(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			// The left-most entry is the original client as recorded by the
			// closest trusted proxy.
			if first, _, ok := strings.Cut(fwd, ","); ok {
				return strings.TrimSpace(first)
			}
			return strings.TrimSpace(fwd)
		}
		if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
			return real
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
