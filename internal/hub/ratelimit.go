package hub

import (
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	defaultSubmitRatePerSec = 200.0
	defaultSubmitBurst      = 400.0
	defaultLookupRatePerSec = 300.0
	defaultLookupBurst      = 600.0
	maxRateLimiterBuckets   = 4096
)

type ipTokenBucket struct {
	tokens   float64
	lastTick time.Time
}

// submitRateLimiter bounds unauthenticated public POST /submit & POST /lookup traffic per client prefix
// using trusted-proxy-verified right-to-left X-Forwarded-For extraction, IPv6 /64 bucketing, and
// GDPR-safe HMAC keys (never clear()-resetting active buckets under IPv6 /128 rotation).
type submitRateLimiter struct {
	mu             sync.Mutex
	rate           float64
	burst          float64
	trustedProxies []netip.Prefix
	salt           [32]byte
	buckets        map[string]*ipTokenBucket
}

func newSubmitRateLimiter(getenv func(string) string) *submitRateLimiter {
	return newEndpointRateLimiter(getenv, "OVERLAY_SUBMIT_RATE_LIMIT", defaultSubmitRatePerSec, defaultSubmitBurst)
}

func newLookupRateLimiter(getenv func(string) string) *submitRateLimiter {
	return newEndpointRateLimiter(getenv, "OVERLAY_LOOKUP_RATE_LIMIT", defaultLookupRatePerSec, defaultLookupBurst)
}

func newEndpointRateLimiter(getenv func(string) string, envKey string, defRate, defBurst float64) *submitRateLimiter {
	rate := defRate
	burst := defBurst
	var trusted []netip.Prefix
	if getenv != nil {
		if raw := strings.TrimSpace(getenv(envKey)); raw != "" {
			if n, err := strconv.ParseFloat(raw, 64); err == nil && n > 0 {
				rate = n
				burst = max(n*2, 1)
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
	return &submitRateLimiter{
		rate:           rate,
		burst:          burst,
		trustedProxies: trusted,
		salt:           core.ProcessHMACSalt(),
		buckets:        make(map[string]*ipTokenBucket, 64),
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
	defer l.mu.Unlock()
	if b := l.buckets[key]; b == nil && len(l.buckets) >= maxRateLimiterBuckets {
		cutoff := now.Add(-2 * time.Minute)
		var oldestKey string
		var oldestTime time.Time
		for k, cur := range l.buckets {
			if cur.lastTick.Before(cutoff) {
				delete(l.buckets, k)
				continue
			}
			if oldestKey == "" || cur.lastTick.Before(oldestTime) {
				oldestKey = k
				oldestTime = cur.lastTick
			}
		}
		if len(l.buckets) >= maxRateLimiterBuckets && oldestKey != "" {
			delete(l.buckets, oldestKey)
		}
	}
	b := l.buckets[key]
	if b == nil {
		b = &ipTokenBucket{tokens: l.burst, lastTick: now}
		l.buckets[key] = b
	} else {
		elapsed := now.Sub(b.lastTick).Seconds()
		if elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
			b.lastTick = now
		}
	}
	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}
