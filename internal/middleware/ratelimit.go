package middleware

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"media-api/pkg/response"
)

// KeyedLimiter is an in-memory token-bucket limiter keyed by an arbitrary
// string (client IP, user subject). Memory is bounded: idle entries are
// swept periodically and, if the table is full, new keys are rejected
// (fail closed) rather than allowing unbounded growth.
//
// It is per-process. Multi-replica deployments should additionally rate
// limit at the edge (AWS WAF / API gateway) for a global view.
type KeyedLimiter struct {
	mu         sync.Mutex
	entries    map[string]*limiterEntry
	limit      rate.Limit
	burst      int
	idleTTL    time.Duration
	maxEntries int
	lastSweep  time.Time
	now        func() time.Time
}

type limiterEntry struct {
	lim      *rate.Limiter
	lastSeen time.Time
}

// NewKeyedLimiter creates a limiter allowing r events per second with the
// given burst per key.
func NewKeyedLimiter(r rate.Limit, burst int) *KeyedLimiter {
	return &KeyedLimiter{
		entries:    make(map[string]*limiterEntry),
		limit:      r,
		burst:      burst,
		idleTTL:    10 * time.Minute,
		maxEntries: 100_000,
		now:        time.Now,
	}
}

// Allow reports whether an event for key may happen now. When it may not,
// retryAfter is a conservative wait hint.
func (l *KeyedLimiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	if now.Sub(l.lastSweep) > time.Minute {
		for k, e := range l.entries {
			if now.Sub(e.lastSeen) > l.idleTTL {
				delete(l.entries, k)
			}
		}
		l.lastSweep = now
	}

	e, found := l.entries[key]
	if !found {
		if len(l.entries) >= l.maxEntries {
			return false, time.Minute
		}
		e = &limiterEntry{lim: rate.NewLimiter(l.limit, l.burst)}
		l.entries[key] = e
	}
	e.lastSeen = now
	if e.lim.AllowN(now, 1) {
		return true, 0
	}
	wait := time.Duration(float64(time.Second) / float64(l.limit))
	return false, wait
}

// RateLimit rejects requests with 429 when the limiter denies the key
// returned by keyFn. An empty key bypasses limiting (keyFn decides scope).
func RateLimit(l *KeyedLimiter, keyFn func(*http.Request) string) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := keyFn(r)
			if key != "" {
				if ok, retry := l.Allow(key); !ok {
					secs := int(math.Ceil(retry.Seconds()))
					w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
					WriteError(w, r, http.StatusTooManyRequests, response.CodeRateLimited, "too many requests")
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ClientIPResolver determines the client IP. X-Forwarded-For is honoured
// only when the direct peer is a trusted proxy; the right-most address that
// is not itself a trusted proxy is used, which cannot be spoofed by clients
// prepending their own values.
type ClientIPResolver struct {
	Trusted []netip.Prefix
}

func (c ClientIPResolver) trusted(a netip.Addr) bool {
	for _, p := range c.Trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ClientIP returns the resolved client IP for r.
func (c ClientIPResolver) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	if len(c.Trusted) == 0 || !c.trusted(peer) {
		return peer.String()
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		a = a.Unmap()
		if !c.trusted(a) {
			return a.String()
		}
	}
	return peer.String()
}
