package hub

import (
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/time/rate"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	defaultSubmitRatePerSec = 200.0
	defaultSubmitBurst      = 400.0
	defaultLookupRatePerSec = 300.0
	defaultLookupBurst      = 600.0
	maxRateLimiterBuckets   = 4096
	rateLimiterBucketTTL    = 10 * time.Minute
)

// submitRateLimiter bounds unauthenticated public POST /submit & POST /lookup traffic per client prefix
// using trusted-proxy-verified right-to-left X-Forwarded-For extraction, IPv6 /64 bucketing, and
// GDPR-safe HMAC keys backed by an O(1) bounded expirable LRU of x/time/rate token buckets.
type submitRateLimiter struct {
	mu             sync.Mutex
	rate           rate.Limit
	burst          int
	trustedProxies []netip.Prefix
	salt           [32]byte
	buckets        *expirable.LRU[string, *rate.Limiter]
}

func newSubmitRateLimiter(getenv func(string) string) *submitRateLimiter {
	return newEndpointRateLimiter(getenv, "OVERLAY_SUBMIT_RATE_LIMIT", defaultSubmitRatePerSec, defaultSubmitBurst)
}

func newLookupRateLimiter(getenv func(string) string) *submitRateLimiter {
	return newEndpointRateLimiter(getenv, "OVERLAY_LOOKUP_RATE_LIMIT", defaultLookupRatePerSec, defaultLookupBurst)
}

func newEndpointRateLimiter(getenv func(string) string, envKey string, defRate, defBurst float64) *submitRateLimiter {
	r := defRate
	b := defBurst
	var trusted []netip.Prefix
	if getenv != nil {
		if raw := strings.TrimSpace(getenv(envKey)); raw != "" {
			if n, err := strconv.ParseFloat(raw, 64); err == nil && n > 0 {
				r = n
				b = max(n*2, 1)
			}
		}
		if tp := strings.TrimSpace(getenv("NEKTAR_TRUSTED_PROXIES")); tp != "" {
			trusted = core.ParseTrustedProxies(tp)
		} else if strings.TrimSpace(getenv("NEKTAR_TRUST_PROXY")) == "1" {
			trusted = core.ParseTrustedProxies("127.0.0.0/8,::1/128")
		}
	}
	if len(trusted) == 0 {
		trusted = core.TrustedProxiesFromEnv()
	}
	burstInt := max(int(b), 1)
	return &submitRateLimiter{
		rate:           rate.Limit(r),
		burst:          burstInt,
		trustedProxies: trusted,
		salt:           core.ProcessHMACSalt(),
		buckets:        expirable.NewLRU[string, *rate.Limiter](maxRateLimiterBuckets, nil, rateLimiterBucketTTL),
	}
}

func (l *submitRateLimiter) AllowRequest(r *http.Request) bool {
	if l == nil || r == nil {
		return true
	}
	if core.IsStrictDirectLoopback(r) {
		return true
	}
	key := core.ClientRateKey(r, l.trustedProxies, l.salt)
	return l.allowKey(key, time.Now())
}

func (l *submitRateLimiter) allowKey(key string, now time.Time) bool {
	l.mu.Lock()
	lim, ok := l.buckets.Get(key)
	if !ok {
		lim = rate.NewLimiter(l.rate, l.burst)
		l.buckets.Add(key, lim)
	}
	l.mu.Unlock()
	return lim.AllowN(now, 1)
}
