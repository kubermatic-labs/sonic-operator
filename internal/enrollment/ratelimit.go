// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// RateLimit bounds the requests the enrollment endpoints accept. They answer
// unauthenticated clients, and every request costs uncached reads of the
// Switch and its join token Secret. Zero values take the defaults.
type RateLimit struct {
	// PerSource and PerSourceBurst limit each client address, in requests
	// per second.
	PerSource      float64
	PerSourceBurst int
	// Global and GlobalBurst limit all clients together.
	Global      float64
	GlobalBurst int
}

// Defaults: a switch posts once and then polls for its certificate every few
// seconds; hundreds of switches enrolling at once stay well below the global
// limit.
const (
	DefaultRatePerSource      = 1
	DefaultRatePerSourceBurst = 10
	DefaultRateGlobal         = 50
	DefaultRateGlobalBurst    = 200

	// maxRateSources bounds the per-source table. A source is forgotten once
	// its bucket is full again; while the table is full of active sources,
	// new sources are refused. Sources enter the table only within the
	// global limit, so with the defaults it holds at most
	// DefaultRateGlobalBurst + DefaultRateGlobal * 10 s = 700 active sources.
	maxRateSources = 10000
)

func (l RateLimit) withDefaults() RateLimit {
	if l.PerSource <= 0 {
		l.PerSource = DefaultRatePerSource
	}
	if l.PerSourceBurst <= 0 {
		l.PerSourceBurst = DefaultRatePerSourceBurst
	}
	if l.Global <= 0 {
		l.Global = DefaultRateGlobal
	}
	if l.GlobalBurst <= 0 {
		l.GlobalBurst = DefaultRateGlobalBurst
	}
	return l
}

type sourceLimiter struct {
	limiter *rate.Limiter
	seen    time.Time
}

type limiter struct {
	cfg     RateLimit
	now     func() time.Time
	mu      sync.Mutex
	global  *rate.Limiter
	sources map[netip.Addr]*sourceLimiter
}

func newLimiter(cfg RateLimit, now func() time.Time) *limiter {
	cfg = cfg.withDefaults()
	return &limiter{
		cfg: cfg, now: now,
		global:  rate.NewLimiter(rate.Limit(cfg.Global), cfg.GlobalBurst),
		sources: map[netip.Addr]*sourceLimiter{},
	}
}

// allow reports whether a request from addr may be served now. For a known
// source the per-source limit is checked first, so a single flooding source
// does not use up the global budget. A new source starts with a full bucket,
// so only the global limit decides its first request, and it is tracked only
// once the global limit let it through. New sources therefore enter the
// table no faster than the global rate, and a client rotating through many
// addresses (an IPv6 /64, for example) cannot fill the table and lock out
// switches that have not been seen yet; it can only use up the global
// budget, which bounds every client together anyway.
func (l *limiter) allow(addr netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if src, ok := l.sources[addr]; ok {
		src.seen = now
		if !src.limiter.AllowN(now, 1) {
			return false
		}
		return l.global.AllowN(now, 1)
	}
	if len(l.sources) >= maxRateSources {
		l.forgetIdle(now)
	}
	if len(l.sources) >= maxRateSources {
		return false
	}
	if !l.global.AllowN(now, 1) {
		return false
	}
	src := &sourceLimiter{limiter: rate.NewLimiter(rate.Limit(l.cfg.PerSource), l.cfg.PerSourceBurst), seen: now}
	src.limiter.AllowN(now, 1)
	l.sources[addr] = src
	return true
}

// forgetIdle drops sources whose bucket has refilled; they are recreated
// full, so forgetting them changes nothing.
func (l *limiter) forgetIdle(now time.Time) {
	refill := time.Duration(float64(l.cfg.PerSourceBurst) / l.cfg.PerSource * float64(time.Second))
	for addr, src := range l.sources {
		if now.Sub(src.seen) > refill {
			delete(l.sources, addr)
		}
	}
}

// limit wraps an enrollment handler with the rate limit.
func (l *limiter) limit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		addr := netip.Addr{}
		if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
			addr = ap.Addr().Unmap()
		}
		if !l.allow(addr) {
			enrollmentRejections.WithLabelValues(ReasonRateLimited).Inc()
			w.Header().Set("Retry-After", strconv.Itoa(int(max(1, 1/l.cfg.PerSource))))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many enrollment requests; retry later"})
			return
		}
		next(w, r)
	}
}
