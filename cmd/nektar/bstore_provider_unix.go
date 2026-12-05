//go:build !windows

package main

import (
	"context"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/chirp"
	"github.com/lightwebinc/bcommon/feepolicy"
	"github.com/lightwebinc/bcommon/mint"
	bstoreprovider "github.com/lightwebinc/bstore/provider"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
)

const (
	defaultMainnetBstoreQuotaBytes     uint64 = 64 << 30 // 64 GiB safe cloud-volume default
	defaultMainnetBstoreUnclaimedBytes uint64 = 4 << 30  // 4 GiB staging cap
	defaultMainnetBstoreMaxObjectBytes uint64 = 64 << 20 // 64 MiB closure cap
	defaultMainnetAcceptThresholdSats  uint64 = 10_000   // 10k sats max 0-conf fast acceptance (vs 25M stock)
	defaultBstoreMinFreeDiskBytes      uint64 = 5 << 30  // 5 GiB hard circuit breaker
	defaultBstoreMinFreeDiskRatio             = 0.08     // 8% free disk/inodes floor
	defaultBstoreUploadPoWBits                = 20
)

func initBstoreProviderData(dataDir string) (string, error) {
	return bstoreprovider.Init(dataDir)
}

func hardenBstoreProviderConfig(cfg *bstoreprovider.Config) {
	if cfg == nil {
		return
	}
	if cfg.QuotaBytes == 0 || cfg.QuotaBytes == 128<<30 {
		cfg.QuotaBytes = defaultMainnetBstoreQuotaBytes
	}
	if cfg.UnclaimedBytes == 0 || cfg.UnclaimedBytes > defaultMainnetBstoreUnclaimedBytes {
		cfg.UnclaimedBytes = min(defaultMainnetBstoreUnclaimedBytes, cfg.QuotaBytes/8)
	}
	if cfg.Policy.MaxObject == 0 || cfg.Policy.MaxObject == 4<<30 {
		cfg.Policy.MaxObject = defaultMainnetBstoreMaxObjectBytes
	}
	if cfg.Mainnet && (cfg.ThresholdSats == nil || *cfg.ThresholdSats > defaultMainnetAcceptThresholdSats) {
		th := defaultMainnetAcceptThresholdSats
		cfg.ThresholdSats = &th
	}
	if cfg.Fee == nil {
		lo := mint.Rate{Sats: 100, Bytes: 1000}
		hi := mint.Rate{Sats: 1000, Bytes: 1000}
		cfg.Fee = &feepolicy.Config{
			MinRate: &lo,
			MaxRate: &hi,
		}
	}
}

func runBstoreProvider(ctx context.Context, cfgPath string) error {
	cfg, err := bstoreprovider.LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	hardenBstoreProviderConfig(cfg)

	outerListen := cfg.Listen
	outerCert := cfg.TLSCert
	outerKey := cfg.TLSKey

	// Bind stock bstore/provider on ephemeral loopback behind Nektar's hardened front guard
	// (enforcing EU HTTP 451 DenyList, statfs disk circuit breaker, PoW/free-tier upload gate, and ReadTimeout).
	cfg.Listen = "127.0.0.1:0"
	cfg.TLSCert = ""
	cfg.TLSKey = ""
	cfg.TrustedProxies = append(cfg.TrustedProxies, "127.0.0.1/32", "::1/128")

	prov, err := bstoreprovider.New(ctx, cfg, bstoreprovider.Options{Logf: log.Printf})
	if err != nil {
		return err
	}
	defer func() {
		_ = prov.Close()
	}()
	if err := prov.Start(ctx); err != nil {
		return err
	}

	targetURL, err := url.Parse("http://" + prov.Addr())
	if err != nil {
		return err
	}
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	dl := policy.NewDenyListFromEnv(cfg.Data)
	powBits := defaultBstoreUploadPoWBits
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_BSTORE_UPLOAD_POW_BITS")); raw != "" {
		if n, pErr := strconv.Atoi(raw); pErr == nil && n >= 0 && n <= 28 {
			powBits = n
		}
	}

	frontHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/nektar/operator" {
			dl.ServeOperatorInfo(w, r)
			return
		}
		// 1. EU / Operator Takedown Gate (HTTP 451 Unavailable For Legal Reasons).
		if strings.HasPrefix(r.URL.Path, "/chirp/v1/") {
			rest := strings.TrimPrefix(r.URL.Path, "/chirp/v1/")
			for _, seg := range strings.Split(rest, "/") {
				if seg == "" || seg == "uploads" || seg == "objects" || seg == "commit" {
					continue
				}
				if parsed, pErr := chirp.ParseIdentifier(seg); pErr == nil {
					hx := hex.EncodeToString(parsed[:])
					if reason, blocked := dl.Check(policy.DenyKindSHA256, hx); blocked {
						dl.WriteHTTP451(w, reason)
						return
					}
					if reason, blocked := dl.Check(policy.DenyKindRoot, hx); blocked {
						dl.WriteHTTP451(w, reason)
						return
					}
				}
			}
		}
		// 2. OS Disk-Free Circuit Breaker (`statfs`) on write/upload paths before ENOSPC wedges SQLite/state.log.
		isWrite := r.Method == http.MethodPost || r.Method == http.MethodPut
		if isWrite && (strings.HasPrefix(r.URL.Path, "/chirp/v1/uploads") || r.URL.Path == "/submit") {
			if dErr := core.CheckDiskCircuitBreaker(cfg.Data, defaultBstoreMinFreeDiskBytes, defaultBstoreMinFreeDiskRatio); dErr != nil {
				http.Error(w, dErr.Error(), http.StatusInsufficientStorage)
				return
			}
		}
		// 3. Anti-Sybil PoW + Free-Tier Size Gate on `POST /chirp/v1/uploads`.
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chirp/v1/uploads") {
			if powBits > 0 && strings.TrimSpace(r.Header.Get("X-BSV-Payment")) == "" {
				now := time.Now().UTC()
				if pErr := core.VerifyPoWSolution(core.ProcessHMACSalt(), "bstore-upload", powBits, r.Header.Get("X-Nektar-PoW"), now); pErr != nil {
					chal := core.IssuePoWChallenge(core.ProcessHMACSalt(), "bstore-upload", powBits, now)
					w.Header().Set("X-Nektar-PoW-Challenge", chal)
					http.Error(w, "solve X-Nektar-PoW-Challenge in X-Nektar-PoW header", http.StatusTooManyRequests)
					return
				}
			}
			if cfg.Policy.HoldUnbountied && r.ContentLength > int64(bstack.DefaultBstoreFreeTierBytes) {
				http.Error(w, "free unbountied capsule tier is capped at 64 KiB", http.StatusPaymentRequired)
				return
			}
		}
		rp.ServeHTTP(w, r)
	})

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", outerListen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           frontHandler,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       120 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() {
		if outerCert != "" && outerKey != "" {
			errCh <- srv.ServeTLS(ln, outerCert, outerKey)
			return
		}
		errCh <- srv.Serve(ln)
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case sErr := <-errCh:
		return sErr
	}
}
