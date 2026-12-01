package bstack

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/siterec"
)

const (
	maxBwebRemittanceBytes = 256 << 10
	maxBwebRemitBEEFBytes  = 128 << 10
	bwebRemitsPerMinute    = 60
)

// BwebRemittance is a BRC-29 settlement remittance posted to `/.well-known/bweb/settle` (docs/spec.md §7).
type BwebRemittance struct {
	Site              string `json:"site"`
	Race              string `json:"race"`
	Rank              int    `json:"rank"`
	Transaction       string `json:"transaction"`
	Terms             string `json:"terms"`
	OutputIndex       uint32 `json:"outputIndex"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
}

// BwebHostTermsConfig configures a serving node's advertised hosting terms (`GET /.well-known/bweb/terms`).
type BwebHostTermsConfig struct {
	Minimum     uint64 `json:"minimum"`
	PerGiBDay   uint64 `json:"perGiBDay"`
	LargestSite uint64 `json:"largestSite"`
	MinDepth    uint32 `json:"minDepth"`
	Location    string `json:"location,omitempty"`
}

// BwebServingHostHandler implements LightBSV `bweb` serving-node routes (`GET /.well-known/bweb/terms`
// and `POST /.well-known/bweb/settle`) per bweb/docs/spec.md §7 and bweb/docs/server.md.
type BwebServingHostHandler struct {
	Minter ChainMinter
	Lookup OverlayLookupFunc
	Terms  BwebHostTermsConfig
	Now    func() time.Time

	mu      sync.Mutex
	taken   map[string]uint64      // "<txid>.<vout>" -> satoshis internalized (idempotent replay)
	buckets map[string][]time.Time // remote IP -> timestamps within last 60s
}

// NewBwebServingHostHandler constructs a serving-node terms + remittance handler.
func NewBwebServingHostHandler(minter ChainMinter, lookup OverlayLookupFunc, cfg BwebHostTermsConfig) *BwebServingHostHandler {
	return &BwebServingHostHandler{
		Minter:  minter,
		Lookup:  lookup,
		Terms:   cfg,
		Now:     time.Now,
		taken:   make(map[string]uint64),
		buckets: make(map[string][]time.Time),
	}
}

func (h *BwebServingHostHandler) now() time.Time {
	if h != nil && h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// ServeHTTP dispatches `/.well-known/bweb/terms` and `/.well-known/bweb/settle`.
func (h *BwebServingHostHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case BwebTermsPath:
		h.handleTerms(w, r)
	case BwebSettlePath:
		h.handleSettle(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *BwebServingHostHandler) handleTerms(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "method not allowed"})
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"service": "bweb",
		"terms":   1,
		"hosting": map[string]any{
			"minimum":     h.Terms.Minimum,
			"perGiBDay":   h.Terms.PerGiBDay,
			"largestSite": h.Terms.LargestSite,
			"minDepth":    h.Terms.MinDepth,
		},
		"location": h.Terms.Location,
		"settle":   true,
	})
}

func (h *BwebServingHostHandler) takeRateToken(remoteAddr string) bool {
	ip, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		ip = remoteAddr
	}
	now := h.now()
	cutoff := now.Add(-time.Minute)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.buckets == nil {
		h.buckets = make(map[string][]time.Time)
	}
	prev := h.buckets[ip]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= bwebRemitsPerMinute {
		h.buckets[ip] = kept
		return false
	}
	kept = append(kept, now)
	h.buckets[ip] = kept
	return true
}

func (h *BwebServingHostHandler) handleSettle(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, v map[string]any, retryAfter string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reply(http.StatusMethodNotAllowed, map[string]any{"error": "POST a remittance"}, "")
		return
	}
	if h.Minter == nil || h.Minter.BRC100Wallet() == nil || h.Minter.Tracker() == nil {
		reply(http.StatusServiceUnavailable, map[string]any{"error": "serving host wallet or headers unavailable"}, "30")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBwebRemittanceBytes+1))
	if err != nil || len(raw) > maxBwebRemittanceBytes {
		reply(http.StatusRequestEntityTooLarge, map[string]any{"error": fmt.Sprintf("remittance exceeds %d bytes", maxBwebRemittanceBytes)}, "")
		return
	}
	var rm BwebRemittance
	if err := json.Unmarshal(raw, &rm); err != nil {
		reply(http.StatusBadRequest, map[string]any{"error": "body is not valid JSON remittance"}, "")
		return
	}

	// Precheck self-consistency before consuming per-IP rate budget (matching bweb/internal/host/remit.go).
	siteID, ok := siterec.ParseSiteID(rm.Site)
	if !ok {
		reply(http.StatusBadRequest, map[string]any{"error": "site must be 64 lower-case hex digits"}, "")
		return
	}
	termsRaw, err := base64.StdEncoding.DecodeString(rm.Terms)
	if err != nil || len(termsRaw) == 0 || len(termsRaw) > maxBwebRemitBEEFBytes {
		reply(http.StatusBadRequest, map[string]any{"error": "invalid terms BEEF base64"}, "")
		return
	}
	settleRaw, err := base64.StdEncoding.DecodeString(rm.Transaction)
	if err != nil || len(settleRaw) == 0 || len(settleRaw) > maxBwebRemitBEEFBytes {
		reply(http.StatusBadRequest, map[string]any{"error": "invalid settlement transaction BEEF base64"}, "")
		return
	}
	termsTx, err := chaintoken.Stored(termsRaw, maxBwebRemitBEEFBytes)
	if err != nil || termsTx == nil {
		reply(http.StatusBadRequest, map[string]any{"error": "terms BEEF does not parse"}, "")
		return
	}
	if !strings.EqualFold(termsTx.TxID().String(), rm.Race) {
		reply(http.StatusBadRequest, map[string]any{"error": "terms txid does not match race"}, "")
		return
	}
	termsRec, termsVout, err := siterec.ReadTerms(termsTx)
	if err != nil {
		reply(http.StatusBadRequest, map[string]any{"error": "terms transaction invalid: " + err.Error()}, "")
		return
	}
	if termsRec.Site != siteID {
		reply(http.StatusBadRequest, map[string]any{"error": "terms record does not name site"}, "")
		return
	}
	if !strings.EqualFold(hex.EncodeToString(termsRec.Owner), rm.SenderIdentityKey) {
		reply(http.StatusBadRequest, map[string]any{"error": "senderIdentityKey does not match terms owner"}, "")
		return
	}
	if rm.Rank < 1 || uint64(rm.Rank) > termsRec.K {
		reply(http.StatusBadRequest, map[string]any{"error": "rank out of range [1..K]"}, "")
		return
	}
	C := siterec.TermsCommitment([32]byte(*termsTx.TxID()), termsVout)
	if rm.DerivationPrefix != storerec.DerivationPrefix(C) || rm.DerivationSuffix != storerec.DerivationSuffix(rm.Rank) {
		reply(http.StatusBadRequest, map[string]any{"error": "derivationPrefix/derivationSuffix do not match race commitment and rank"}, "")
		return
	}
	settleTx, err := chaintoken.Stored(settleRaw, maxBwebRemitBEEFBytes)
	if err != nil || settleTx == nil {
		reply(http.StatusBadRequest, map[string]any{"error": "settlement BEEF does not parse"}, "")
		return
	}
	if uint64(rm.OutputIndex) >= uint64(len(settleTx.Outputs)) || settleTx.Outputs[rm.OutputIndex] == nil || settleTx.Outputs[rm.OutputIndex].LockingScript == nil {
		reply(http.StatusBadRequest, map[string]any{"error": "outputIndex out of range"}, "")
		return
	}
	spendsHosting := false
	termsHash := *termsTx.TxID()
	for _, in := range settleTx.Inputs {
		if in.SourceTXID != nil && *in.SourceTXID == termsHash && in.SourceTxOutIndex == termsRec.Vout {
			spendsHosting = true
			break
		}
	}
	if !spendsHosting {
		reply(http.StatusBadRequest, map[string]any{"error": "settlement does not spend race hosting output"}, "")
		return
	}

	if !h.takeRateToken(r.RemoteAddr) {
		reply(http.StatusTooManyRequests, map[string]any{"error": "too many remittances from this address"}, "60")
		return
	}

	// Verify both transactions are mined under this node's own headers (202 if unmined or ahead of tip; 503 if headers fail).
	headers := h.Minter.Tracker()
	if code, msg := checkRemitMined(r.Context(), termsTx, headers); code != 0 {
		reply(code, map[string]any{"accepted": false, "held": code == http.StatusAccepted, "description": msg}, "60")
		return
	}
	if code, msg := checkRemitMined(r.Context(), settleTx, headers); code != 0 {
		reply(code, map[string]any{"accepted": false, "held": code == http.StatusAccepted, "description": msg}, "60")
		return
	}

	// Verify sender is the verified owner of `site` via ls_bweb.
	if h.Lookup != nil {
		siteOuts, lErr := h.Lookup(r.Context(), siterec.LookupService, map[string]string{
			"kind": "site",
			"site": rm.Site,
		})
		if lErr != nil {
			reply(http.StatusServiceUnavailable, map[string]any{"error": "ls_bweb unavailable: " + lErr.Error()}, "30")
			return
		}
		ownerOK := false
		for _, o := range siteOuts {
			stx, pErr := chaintoken.Stored(o.Beef, siterec.DefaultMaxBEEF)
			if pErr != nil {
				continue
			}
			mined, mErr := chaintoken.MinedCheck(r.Context(), stx, headers)
			if mErr != nil || !mined {
				continue
			}
			sRec, _, rErr := siterec.ReadSite(stx)
			if rErr == nil && sRec.Site == siteID && bytes.Equal(sRec.Owner, termsRec.Owner) {
				ownerOK = true
				break
			}
		}
		if !ownerOK {
			reply(http.StatusBadRequest, map[string]any{"error": "terms owner is not the verified site owner on ls_bweb"}, "")
			return
		}
	}

	// Verify settlement output pays the key BRC-29 derives for this node's identity key.
	senderPub, err := ec.PublicKeyFromString(rm.SenderIdentityKey)
	if err != nil {
		reply(http.StatusBadRequest, map[string]any{"error": "invalid senderIdentityKey"}, "")
		return
	}
	kRes, err := h.Minter.BRC100Wallet().GetPublicKey(r.Context(), sdkwallet.GetPublicKeyArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID: storerec.SettleProtocol,
			KeyID:      rm.DerivationPrefix + " " + rm.DerivationSuffix,
			Counterparty: sdkwallet.Counterparty{
				Type:         sdkwallet.CounterpartyTypeOther,
				Counterparty: senderPub,
			},
		},
		ForSelf: boolPtr(true),
	}, Originator)
	if err != nil || kRes == nil || kRes.PublicKey == nil {
		reply(http.StatusBadRequest, map[string]any{"error": "cannot derive BRC-29 payment key"}, "")
		return
	}
	wantAddr, err := script.NewAddressFromPublicKey(kRes.PublicKey, true)
	if err != nil {
		reply(http.StatusBadRequest, map[string]any{"error": "invalid derived address"}, "")
		return
	}
	wantLock, err := p2pkh.Lock(wantAddr)
	if err != nil {
		reply(http.StatusBadRequest, map[string]any{"error": "cannot build expected lock"}, "")
		return
	}
	out := settleTx.Outputs[rm.OutputIndex]
	if !bytes.Equal(*out.LockingScript, *wantLock) {
		reply(http.StatusBadRequest, map[string]any{"error": "settlement output does not pay this node's BRC-29 derived key"}, "")
		return
	}

	opKey := fmt.Sprintf("%s.%d", settleTx.TxID().String(), rm.OutputIndex)
	h.mu.Lock()
	if prevSats, dup := h.taken[opKey]; dup {
		h.mu.Unlock()
		reply(http.StatusOK, map[string]any{
			"accepted":    true,
			"txid":        settleTx.TxID().String(),
			"outputIndex": rm.OutputIndex,
			"satoshis":    prevSats,
			"rank":        rm.Rank,
		}, "")
		return
	}
	h.mu.Unlock()

	atomicBEEF, err := settleTx.AtomicBEEF(false)
	if err != nil {
		atomicBEEF = settleRaw
	}
	sats, err := h.Minter.InternalizeBRC29(
		r.Context(),
		atomicBEEF,
		rm.OutputIndex,
		rm.DerivationPrefix,
		rm.DerivationSuffix,
		rm.SenderIdentityKey,
		fmt.Sprintf("bweb hosting race %s rank %d", rm.Race[:12], rm.Rank),
	)
	if err != nil {
		reply(http.StatusServiceUnavailable, map[string]any{"error": "internalize payment failed: " + err.Error()}, "30")
		return
	}
	if sats == 0 {
		sats = out.Satoshis
	}
	h.mu.Lock()
	if h.taken == nil {
		h.taken = make(map[string]uint64)
	}
	h.taken[opKey] = sats
	h.mu.Unlock()

	reply(http.StatusOK, map[string]any{
		"accepted":    true,
		"txid":        settleTx.TxID().String(),
		"outputIndex": rm.OutputIndex,
		"satoshis":    sats,
		"rank":        rm.Rank,
	}, "")
}

func checkRemitMined(ctx context.Context, tx *transaction.Transaction, headers interface {
	IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error)
	CurrentHeight(context.Context) (uint32, error)
}) (int, string) {
	if tx == nil || tx.MerklePath == nil {
		return http.StatusAccepted, "transaction has no Merkle proof yet"
	}
	tip, err := headers.CurrentHeight(ctx)
	if err != nil {
		return http.StatusServiceUnavailable, "headers height unavailable: " + err.Error()
	}
	if tx.MerklePath.BlockHeight > tip {
		return http.StatusAccepted, fmt.Sprintf("block %d is past header tip %d", tx.MerklePath.BlockHeight, tip)
	}
	ok, err := chaintoken.MinedCheck(ctx, tx, headers)
	if err != nil {
		return http.StatusServiceUnavailable, "headers verification failed: " + err.Error()
	}
	if !ok {
		return http.StatusBadRequest, "transaction Merkle proof does not verify against headers"
	}
	return 0, ""
}
