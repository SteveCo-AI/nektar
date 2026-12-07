package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	defaultSponsorHourlyCapSats     uint64 = 5_000
	defaultSponsorDailyCapSats      uint64 = 50_000
	defaultMainnetReserveFloorSats  uint64 = 250_000
	defaultTestnetReserveFloorSats  uint64 = 25_000
	defaultFaucetDailyCapSats       uint64 = 50_000
	defaultSponsorPoWBits                  = 20
	maxTrackedSponsorClaims                = 8192
)

// SponsorStatus exposes live Sponsor-Treasury & Faucet circuit-breaker metrics for /v1/metrics and /readyz.
type SponsorStatus struct {
	SponsorEnabled      bool   `json:"sponsorEnabled"`
	HourlySpentSats     uint64 `json:"hourlySpentSats"`
	HourlyCapSats       uint64 `json:"hourlyCapSats"`
	DailySpentSats      uint64 `json:"dailySpentSats"`
	DailyCapSats        uint64 `json:"dailyCapSats"`
	FaucetDailySpent    uint64 `json:"faucetDailySpentSats"`
	FaucetDailyCap      uint64 `json:"faucetDailyCapSats"`
	ReserveFloorSats    uint64 `json:"reserveFloorSats"`
	RemainingBudgetSats uint64 `json:"remainingBudgetSats"`
	CircuitTripped      bool   `json:"circuitTripped"`
}

// sponsorBreaker serializes all public sponsorship (`POST /v1/postage/sponsor`) and testnet faucet
// (`POST /v1/faucet`) outlays behind hard hourly/daily satoshi caps, a strict wallet reserve floor,
// subnet & pubkey anti-Sybil dedup, and stateless Hashcash PoW challenges — completely isolated from
// the node's operational SpendGuard budget.
type sponsorBreaker struct {
	mu               sync.Mutex
	hourWindow       int64
	dayWindow        int64
	hourlySpentSats  uint64
	dailySpentSats   uint64
	faucetDayWindow  int64
	faucetDailySpent uint64
	claimedKeys      map[string]int64 // pubkey / fundingPub / recipientAddr -> unix expiry
	subnetHits       map[string][]int64
}

func newSponsorBreaker() *sponsorBreaker {
	return &sponsorBreaker{
		claimedKeys: make(map[string]int64),
		subnetHits:  make(map[string][]int64),
	}
}

func parseEnvUint64OrDefault(key string, def uint64) uint64 {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 64); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func (a *App) sponsorConfig() (enabled bool, hourlyCap, dailyCap, faucetCap, reserveFloor uint64, powBits int) {
	isMain := a.mem != nil && a.mem.Chain() != nil && a.mem.Chain().Mainnet()
	if isMain {
		enabled = os.Getenv("NEKTAR_SPONSOR_ENABLED") == "1"
		reserveFloor = parseEnvUint64OrDefault("NEKTAR_SPONSOR_RESERVE_FLOOR_SATS", defaultMainnetReserveFloorSats)
	} else {
		enabled = a.cfg.Hub != nil && os.Getenv("NEKTAR_SPONSOR_ENABLED") != "0"
		reserveFloor = parseEnvUint64DefaultZero("NEKTAR_SPONSOR_RESERVE_FLOOR_SATS", defaultTestnetReserveFloorSats)
	}
	hourlyCap = parseEnvUint64OrDefault("NEKTAR_SPONSOR_HOURLY_CAP_SATS", defaultSponsorHourlyCapSats)
	dailyCap = parseEnvUint64OrDefault("NEKTAR_SPONSOR_DAILY_CAP_SATS", defaultSponsorDailyCapSats)
	faucetCap = parseEnvUint64OrDefault("NEKTAR_FAUCET_DAILY_CAP", defaultFaucetDailyCapSats)
	powBits = defaultSponsorPoWBits
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_SPONSOR_POW_BITS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 && n <= 28 {
			powBits = n
		}
	}
	return
}

func parseEnvUint64DefaultZero(key string, def uint64) uint64 {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 64); err == nil {
			return v
		}
	}
	return def
}

// SponsorStatusSnapshot returns current Sponsor-Treasury & Faucet circuit-breaker counters.
func (a *App) SponsorStatusSnapshot() SponsorStatus {
	enabled, hourlyCap, dailyCap, faucetCap, reserveFloor, _ := a.sponsorConfig()
	var bal uint64
	if a.mem != nil && a.mem.Chain() != nil {
		bal = a.mem.Chain().BalanceSats()
	}
	now := time.Now().UTC()
	curHour := now.Unix() / 3600
	curDay := now.Unix() / 86400

	a.sponsor.mu.Lock()
	hSpent := a.sponsor.hourlySpentSats
	if a.sponsor.hourWindow != curHour {
		hSpent = 0
	}
	dSpent := a.sponsor.dailySpentSats
	if a.sponsor.dayWindow != curDay {
		dSpent = 0
	}
	fSpent := a.sponsor.faucetDailySpent
	if a.sponsor.faucetDayWindow != curDay {
		fSpent = 0
	}
	a.sponsor.mu.Unlock()

	var rem uint64
	if bal > reserveFloor {
		rem = bal - reserveFloor
	}
	if dailyCap > dSpent && dailyCap-dSpent < rem {
		rem = dailyCap - dSpent
	} else if dailyCap <= dSpent {
		rem = 0
	}
	tripped := bal <= reserveFloor || hSpent >= hourlyCap || dSpent >= dailyCap
	return SponsorStatus{
		SponsorEnabled:      enabled,
		HourlySpentSats:     hSpent,
		HourlyCapSats:       hourlyCap,
		DailySpentSats:      dSpent,
		DailyCapSats:        dailyCap,
		FaucetDailySpent:    fSpent,
		FaucetDailyCap:      faucetCap,
		ReserveFloorSats:    reserveFloor,
		RemainingBudgetSats: rem,
		CircuitTripped:      tripped,
	}
}

func (s *sponsorBreaker) pruneLocked(nowUnix int64) {
	if len(s.claimedKeys) >= maxTrackedSponsorClaims {
		for k, exp := range s.claimedKeys {
			if nowUnix >= exp {
				delete(s.claimedKeys, k)
			}
		}
	}
	if len(s.subnetHits) >= maxRateLimitKeys {
		cutoff := nowUnix - 3600
		for k, tsList := range s.subnetHits {
			var kept []int64
			for _, ts := range tsList {
				if ts >= cutoff {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(s.subnetHits, k)
			} else {
				s.subnetHits[k] = kept
			}
		}
	}
}

func (s *sponsorBreaker) allowSubnetLocked(subnetKey string, nowUnix int64, maxPerHour int) bool {
	cutoff := nowUnix - 3600
	list := s.subnetHits[subnetKey]
	kept := list[:0]
	for _, ts := range list {
		if ts >= cutoff {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= maxPerHour {
		s.subnetHits[subnetKey] = kept
		return false
	}
	if len(s.subnetHits) >= maxRateLimitKeys && len(kept) == 0 {
		return false
	}
	s.subnetHits[subnetKey] = append(kept, nowUnix)
	return true
}

// handlePostageSponsor (`POST /v1/postage/sponsor`) sponsors a single 1-sat `nk\x02` PushDrop
// carrier funding slot locked to the caller's derived funding pubkey — NEVER spendable P2PKH cash —
// guarded by Hashcash PoW, /24+/48 subnet caps, 7-day pubkey dedup, hourly/daily satoshi caps,
// and an atomic Hub wallet reserve floor.
func (a *App) handlePostageSponsor(w http.ResponseWriter, r *http.Request) {
	enabled, hourlyCap, dailyCap, _, reserveFloor, powBits := a.sponsorConfig()
	if !enabled {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "postage sponsorship is disabled on this node (set NEKTAR_SPONSOR_ENABLED=1 to enable)",
		})
		return
	}
	var in struct {
		PubKey           string `json:"pubKey"`
		FundingScriptHex string `json:"fundingScriptHex"`
		Count            int    `json:"count,omitempty"`
		PoW              string `json:"pow,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	now := time.Now().UTC()
	if powBits > 0 {
		// Escalate PoW difficulty by +2 bits when >50% of hourly sponsor cap is consumed.
		st := a.SponsorStatusSnapshot()
		reqBits := powBits
		if st.HourlyCapSats > 0 && st.HourlySpentSats*2 >= st.HourlyCapSats {
			reqBits = min(powBits+2, 26)
		}
		powHeader := strings.TrimSpace(r.Header.Get("X-Nektar-PoW"))
		if powHeader == "" {
			powHeader = strings.TrimSpace(in.PoW)
		}
		if err := core.VerifyPoWSolution(core.ProcessHMACSalt(), "postage-sponsor", reqBits, powHeader, now); err != nil {
			chal := core.IssuePoWChallenge(core.ProcessHMACSalt(), "postage-sponsor", reqBits, now)
			w.Header().Set("X-Nektar-PoW-Challenge", chal)
			status := http.StatusPaymentRequired
			if brc104CallerFrom(r.Context()) != nil {
				// Return 429 inside BRC-104 sessions so AuthFetch does not interpret a PoW challenge as a BRC-105 payment gate.
				status = http.StatusTooManyRequests
			}
			writeJSON(w, status, map[string]any{
				"error":        "pow_challenge_required",
				"powChallenge": chal,
				"powBits":      reqBits,
				"hint":         "Solve X-Nektar-PoW-Challenge and retry with pow field (over BRC-104) or X-Nektar-PoW header.",
			})
			return
		}
	}

	who := brc104CallerFrom(r.Context())
	if who == nil || strings.TrimSpace(who.Hex) == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "BRC-104 mutual authentication is required to claim sponsored postage",
		})
		return
	}
	callerPubHex := strings.ToLower(strings.TrimSpace(who.Hex))
	if strings.TrimSpace(in.PubKey) != "" && !strings.EqualFold(strings.TrimSpace(in.PubKey), callerPubHex) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "pubKey does not match BRC-104 authenticated caller",
		})
		return
	}
	slotCount := in.Count
	if slotCount <= 0 {
		slotCount = 1
	}
	if slotCount > 4 {
		slotCount = 4
	}
	idPub, err := guard.ParsePubKeyHex(callerPubHex)
	if err != nil || idPub == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid 66-hex compressed BRC-104 caller pubKey is required"})
		return
	}
	var fundLock *script.Script
	var fundPubHex string
	if rawHex := strings.TrimSpace(in.FundingScriptHex); rawHex != "" {
		sb, dErr := hex.DecodeString(rawHex)
		if dErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid fundingScriptHex"})
			return
		}
		ls := script.Script(sb)
		fPub, ok := carrier.DecodeFunding(&ls, bstack.TagFunding)
		if !ok || fPub == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fundingScriptHex must be a canonical nk\\x02 PushDrop funding script"})
			return
		}
		fundLock = &ls
		fundPubHex = hex.EncodeToString(fPub.Compressed())
	} else {
		ls := &script.Script{}
		_ = ls.AppendPushData(idPub.Compressed())
		_ = ls.AppendOpcodes(script.OpCHECKSIG)
		_ = ls.AppendPushData(bstack.TagFunding)
		_ = ls.AppendOpcodes(script.OpDROP)
		if _, ok := carrier.DecodeFunding(ls, bstack.TagFunding); !ok {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to construct canonical nk\\x02 funding script"})
			return
		}
		fundLock = ls
		fundPubHex = hex.EncodeToString(idPub.Compressed())
	}

	subnetKey := core.ClientSubnetSybilKey(r, core.TrustedProxiesFromEnv(), core.ProcessHMACSalt())
	idKey := "pub:" + strings.ToLower(hex.EncodeToString(idPub.Compressed()))
	fKey := "fpub:" + strings.ToLower(fundPubHex)
	nowUnix := now.Unix()
	curHour := nowUnix / 3600
	curDay := nowUnix / 86400

	a.sponsor.mu.Lock()
	defer a.sponsor.mu.Unlock()
	a.sponsor.pruneLocked(nowUnix)
	if a.sponsor.hourWindow != curHour {
		a.sponsor.hourWindow = curHour
		a.sponsor.hourlySpentSats = 0
	}
	if a.sponsor.dayWindow != curDay {
		a.sponsor.dayWindow = curDay
		a.sponsor.dailySpentSats = 0
	}
	if exp := a.sponsor.claimedKeys[idKey]; exp > nowUnix {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "pubkey already claimed sponsored postage within cooldown window"})
		return
	}
	if exp := a.sponsor.claimedKeys[fKey]; exp > nowUnix {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "funding key already claimed sponsored postage within cooldown window"})
		return
	}
	if !a.sponsor.allowSubnetLocked(subnetKey, nowUnix, 3) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "subnet sponsor rate limit exceeded"})
		return
	}
	const estMaxOutlay uint64 = 250 // 1 sat output + miner fee headroom
	if a.sponsor.hourlySpentSats+estMaxOutlay > hourlyCap || a.sponsor.dailySpentSats+estMaxOutlay > dailyCap {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "sponsor treasury circuit breaker tripped (hourly/daily cap reached)"})
		return
	}
	bal := a.mem.Chain().BalanceSats()
	if bal < reserveFloor+estMaxOutlay {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "sponsor treasury reserve floor reached"})
		return
	}

	bCtx := nwallet.WithOverrideGuard(r.Context())
	sponsorOuts := make([]*transaction.TransactionOutput, slotCount)
	for i := range sponsorOuts {
		sponsorOuts[i] = &transaction.TransactionOutput{Satoshis: 1, LockingScript: fundLock}
	}
	tx, fee, spend, bErr := a.mem.Chain().BuildFundedTx(bCtx, sponsorOuts)
	if bErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": bErr.Error()})
		return
	}
	totalCost := spend + fee
	if a.sponsor.hourlySpentSats+totalCost > hourlyCap || a.sponsor.dailySpentSats+totalCost > dailyCap || bal < reserveFloor+totalCost {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "sponsor treasury budget exceeded"})
		return
	}
	txid, bErr := a.mem.Chain().Broadcast(bCtx, tx, fee, spend)
	if bErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": bErr.Error()})
		return
	}
	a.sponsor.hourlySpentSats += totalCost
	a.sponsor.dailySpentSats += totalCost
	cooldownExp := nowUnix + 7*86400
	a.sponsor.claimedKeys[idKey] = cooldownExp
	a.sponsor.claimedKeys[fKey] = cooldownExp

	beef, _ := tx.AtomicBEEF(false)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"txid":    txid,
		"vout":    0,
		"count":   slotCount,
		"sats":    uint64(slotCount),
		"beefHex": hex.EncodeToString(beef),
	})
}

func (a *App) dripGuardedTestnetFaucet(ctx context.Context, r *http.Request, recipientAddr string) (string, string, uint64, error) {
	if a.mem == nil || a.mem.Chain() == nil {
		return "", "", 0, errors.New("faucet: chain port unavailable")
	}
	if a.mem.Chain().Mainnet() {
		return "", "", 0, errors.New("faucet is disabled on mainnet")
	}
	addr, err := script.NewAddressFromString(strings.TrimSpace(recipientAddr))
	if err != nil {
		return "", "", 0, fmt.Errorf("faucet: invalid recipient address: %w", err)
	}
	lock, err := p2pkh.Lock(addr)
	if err != nil {
		return "", "", 0, err
	}
	_, _, _, faucetDailyCap, reserveFloor, _ := a.sponsorConfig()
	const dripSats uint64 = 2_000
	nowUnix := time.Now().UTC().Unix()
	curDay := nowUnix / 86400
	addrKey := "faucet:" + strings.ToLower(addr.AddressString)
	subnetKey := "faucet-sub:" + core.ClientSubnetSybilKey(r, core.TrustedProxiesFromEnv(), core.ProcessHMACSalt())

	a.sponsor.mu.Lock()
	defer a.sponsor.mu.Unlock()
	a.sponsor.pruneLocked(nowUnix)
	if a.sponsor.faucetDayWindow != curDay {
		a.sponsor.faucetDayWindow = curDay
		a.sponsor.faucetDailySpent = 0
	}
	if exp := a.sponsor.claimedKeys[addrKey]; exp > nowUnix {
		return "", "", 0, errors.New("recipient address already claimed testnet faucet within 24h cooldown")
	}
	if !a.sponsor.allowSubnetLocked(subnetKey, nowUnix, 5) {
		return "", "", 0, errors.New("faucet subnet rate limit exceeded — try again later")
	}
	if a.sponsor.faucetDailySpent+dripSats+250 > faucetDailyCap {
		return "", "", 0, errors.New("daily testnet faucet cap reached on this Hub")
	}
	if a.mem.Chain().BalanceSats() < reserveFloor+dripSats+250 {
		return "", "", 0, errors.New("faucet reserve floor reached on this testnet node")
	}
	bCtx := nwallet.WithOverrideGuard(ctx)
	tx, fee, spend, err := a.mem.Chain().BuildFundedTx(bCtx, []*transaction.TransactionOutput{
		{Satoshis: dripSats, LockingScript: lock},
	})
	if err != nil {
		return "", "", 0, err
	}
	totalCost := spend + fee
	if a.sponsor.faucetDailySpent+totalCost > faucetDailyCap {
		return "", "", 0, errors.New("daily testnet faucet cap reached on this Hub")
	}
	txid, err := a.mem.Chain().Broadcast(bCtx, tx, fee, spend)
	if err != nil {
		return "", "", 0, err
	}
	a.sponsor.faucetDailySpent += totalCost
	a.sponsor.claimedKeys[addrKey] = nowUnix + 86400
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		return txid, "", dripSats, nil
	}
	return txid, hex.EncodeToString(beef), dripSats, nil
}
