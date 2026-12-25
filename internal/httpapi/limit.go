package httpapi

import (
	"crypto/sha256"
	"math"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	maxBuckets = 100_000
	maxKnown   = 10_000
	overflow   = "\x00overflow" // not a key ID, a principal or an address
)

// limiter is a token bucket per key. It protects one process; it is not a spending control.
// When its table is full, keys it does not know share one bucket.
type limiter struct {
	rate, burst float64
	max         int
	now         func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	swept   time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newLimiter(rps float64) *limiter {
	return &limiter{rate: rps, burst: math.Max(1, 2*rps), max: maxBuckets, now: time.Now, buckets: map[string]*bucket{}}
}

// allow takes one token, or returns how long until there is one.
func (l *limiter) allow(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if idle := now.Sub(l.swept); idle > time.Minute || len(l.buckets) >= l.max && idle > time.Second {
		for k, b := range l.buckets {
			if l.refill(b, now) >= l.burst {
				delete(l.buckets, k)
			}
		}
		l.swept = now
	}
	b := l.buckets[key]
	if b == nil && len(l.buckets) >= l.max {
		key = overflow
		b = l.buckets[key]
	}
	if b == nil {
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
	}
	b.tokens, b.at = l.refill(b, now), now
	if b.tokens < 1 {
		return time.Duration((1 - b.tokens) / l.rate * float64(time.Second)), false
	}
	b.tokens--
	return 0, true
}

func (l *limiter) refill(b *bucket, now time.Time) float64 {
	return math.Min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.rate)
}

// refund gives back a token taken by allow.
func (l *limiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		b = l.buckets[overflow]
	}
	if b != nil {
		b.tokens = math.Min(l.burst, b.tokens+1)
	}
}

// keySet remembers hashes of secrets that worked recently. It grants nothing: every request is
// still authenticated. It only exempts working keys from the limit on failures, because many
// clients can share one address behind a proxy.
type keySet struct {
	max  int
	mu   sync.Mutex
	keys map[[sha256.Size]byte]struct{}
}

func newKeySet(size int) *keySet {
	return &keySet{max: size, keys: map[[sha256.Size]byte]struct{}{}}
}

func (s *keySet) has(secret string) bool {
	h := sha256.Sum256([]byte(secret))
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.keys[h]
	return ok
}

func (s *keySet) add(secret string) {
	h := sha256.Sum256([]byte(secret))
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.keys) >= s.max {
		clear(s.keys)
	}
	s.keys[h] = struct{}{}
}

func (s *keySet) remove(secret string) {
	h := sha256.Sum256([]byte(secret))
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.keys, h)
}

// clientAddress is the address in ClientIPHeader if that is set, else of the connection.
// X-Forwarded-For is ignored, because anyone can send it.
func (s *server) clientAddress(r *http.Request) string {
	if s.ClientIPHeader == "" {
		return clientAddress(r.RemoteAddr)
	}
	if values := r.Header.Values(s.ClientIPHeader); len(values) == 1 {
		if addr, err := netip.ParseAddr(strings.TrimSpace(values[0])); err == nil {
			return network(addr)
		}
	}
	s.noAddress.Do(func() {
		s.Logger.Warn("a request came without a usable address in the client address header; such callers share one limit", "header", s.ClientIPHeader)
	})
	return "unknown"
}

func clientAddress(remote string) string {
	ap, err := netip.ParseAddrPort(remote)
	if err != nil {
		return "unknown"
	}
	return network(ap.Addr())
}

// network is what counts as one caller. An IPv6 client usually controls a whole /64.
func network(addr netip.Addr) string {
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.String()
		}
	}
	return addr.String()
}
