//go:build !windows

package hub

import (
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultSubmitRatePerSec = 200.0
	defaultSubmitBurst      = 400.0
	maxRateLimiterBuckets   = 4096
)

type ipTokenBucket struct {
	tokens   float64
	lastTick time.Time
}

// submitRateLimiter bounds unauthenticated public POST /submit traffic per remote IP (DEV-16).
// Loopback addresses and verified overlay-bridge submissions bypass the remote IP bucket.
type submitRateLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	buckets map[string]*ipTokenBucket
}

func newSubmitRateLimiter(getenv func(string) string) *submitRateLimiter {
	rate := defaultSubmitRatePerSec
	burst := defaultSubmitBurst
	if getenv != nil {
		if raw := strings.TrimSpace(getenv("OVERLAY_SUBMIT_RATE_LIMIT")); raw != "" {
			if n, err := strconv.ParseFloat(raw, 64); err == nil && n > 0 {
				rate = n
				burst = max(n*2, 1)
			}
		}
	}
	return &submitRateLimiter{
		rate:    rate,
		burst:   burst,
		buckets: make(map[string]*ipTokenBucket, 64),
	}
}

func (l *submitRateLimiter) AllowRequest(r *http.Request) bool {
	if l == nil || r == nil {
		return true
	}
	host := remoteIPOf(r)
	if host == "" {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsLoopback() {
		return true
	}
	return l.allowKey(host, time.Now())
}

func (l *submitRateLimiter) allowKey(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) >= maxRateLimiterBuckets {
		cutoff := now.Add(-2 * time.Minute)
		for k, b := range l.buckets {
			if b.lastTick.Before(cutoff) {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) >= maxRateLimiterBuckets {
			clear(l.buckets)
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

func remoteIPOf(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}
