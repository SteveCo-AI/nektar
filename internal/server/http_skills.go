package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/tee"
	"github.com/lightwebinc/bcommon/guard"
)

const (
	skillExecCachePrefix     = "skill_exec:"
	skillExecCacheTTLSeconds = 24 * 3600
	skillExecCacheMaxEntries = 10000
)

// PublicSkillCatalogItem summarizes one active Pay-Per-Call WASM skill in `GET /v1/skills/catalog`.
// Plaintext .wasm bytes and encryption keys are NEVER exposed here.
type PublicSkillCatalogItem struct {
	Shard         string          `json:"shard"`
	Name          string          `json:"name"`
	Version       string          `json:"version"`
	CommitHash    string          `json:"commitHash"`
	ExecutionMode string          `json:"executionMode"`
	CallPriceSats uint64          `json:"callPriceSats"`
	SellerPub     string          `json:"sellerPub"`
	BboxOffice    string          `json:"bboxOffice"`
	InvokeURL     string          `json:"invokeUrl,omitempty"`
	UnsealURL     string          `json:"unsealUrl,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema  json.RawMessage `json:"outputSchema,omitempty"`
	Manifest      any             `json:"manifest"`
	Domains       []string        `json:"domains,omitempty"`
	UpdatedAt     int64           `json:"updatedAt"`
}

// HostedSkillInvokeRequest is the request body for Mode 2 `POST /v1/boxes/invoke`.
type HostedSkillInvokeRequest struct {
	Box        string          `json:"box,omitempty"`
	Skill      string          `json:"skill,omitempty"`
	Version    string          `json:"version,omitempty"`
	CommitHash string          `json:"commitHash,omitempty"`
	Input      json.RawMessage `json:"input"`
}

func (r HostedSkillInvokeRequest) targetName() string {
	if s := strings.TrimSpace(r.Box); s != "" {
		return s
	}
	return strings.TrimSpace(r.Skill)
}

// HostedSkillInvokeResponse is returned by Mode 2 `POST /v1/boxes/invoke`.
type HostedSkillInvokeResponse struct {
	OK            bool                      `json:"ok"`
	Box           string                    `json:"box"`
	Skill         string                    `json:"skill,omitempty"`
	Version       string                    `json:"version"`
	CommitHash    string                    `json:"commitHash"`
	ExecutionMode string                    `json:"executionMode"`
	PaymentTxID   string                    `json:"paymentTxId"`
	PaidSats      uint64                    `json:"paidSats"`
	Output        string                    `json:"output"`
	ReceiptToken  string                    `json:"receiptToken"`
	Receipt       *sandbox.ExecutionReceipt `json:"receipt,omitempty"`
	ElapsedMs     int64                     `json:"elapsedMs"`
}

type cachedSkillExecEntry struct {
	InputSHA256 string                    `json:"inputSha256"`
	CachedAt    int64                     `json:"cachedAt"`
	Response    HostedSkillInvokeResponse `json:"response"`
}

func (a *App) registerSkillRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/boxes/catalog", a.handleSkillsCatalog)
	mux.Handle("POST /v1/boxes/unseal", a.withBRC104Optional(http.HandlerFunc(a.handleSkillsUnseal)))
	mux.Handle("POST /v1/boxes/invoke", a.withBRC104Optional(http.HandlerFunc(a.handleSkillsInvoke)))
}

func (a *App) resolvedSkillBaseURL(r *http.Request) string {
	if pub := strings.TrimRight(strings.TrimSpace(a.cfg.PublicURL), "/"); pub != "" {
		return pub
	}
	if r == nil || strings.TrimSpace(r.Host) == "" {
		return ""
	}
	scheme := "http"
	if isHTTPSRequest(r, a.cfg.PublicURL) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (a *App) sellerDefaultBboxOffice() string {
	if a.broker != nil {
		if off := a.broker.PrimaryBboxOffice(); off != "" {
			return off
		}
	}
	return bstack.NormalizeBboxOffice("nektar")
}

func (a *App) handleSkillsCatalog(w http.ResponseWriter, r *http.Request) {
	entries, err := a.mem.ListPublishedTEESkills()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	base := a.resolvedSkillBaseURL(r)
	unsealURL := "/v1/boxes/unseal"
	invokeURL := "/v1/boxes/invoke"
	if base != "" {
		unsealURL = base + "/v1/boxes/unseal"
		invokeURL = base + "/v1/boxes/invoke"
	}
	defOffice := a.sellerDefaultBboxOffice()
	sellerPub := a.sellerMarketPub()
	items := make([]PublicSkillCatalogItem, 0, len(entries))
	for _, e := range entries {
		// Never mutate e.Manifest before emitting it in the catalog — mutating fields like
		// SellerBboxOffice breaks the author's ECDSA signature verified by Broker.CallTEESkill.
		man := e.Manifest
		itemOffice := man.SellerBboxOffice
		if itemOffice == "" {
			itemOffice = defOffice
		}
		itemSellerPub := man.SellerPubHex
		if itemSellerPub == "" {
			itemSellerPub = sellerPub
		}
		item := PublicSkillCatalogItem{
			Shard:         e.Shard,
			Name:          e.Name,
			Version:       e.Version,
			CommitHash:    e.CommitHash,
			ExecutionMode: man.EffectiveExecutionMode(),
			CallPriceSats: man.CallPriceSats,
			SellerPub:     itemSellerPub,
			BboxOffice:    itemOffice,
			InputSchema:   man.InputSchema,
			OutputSchema:  man.OutputSchema,
			Manifest:      man,
			Domains:       e.Domains,
			UpdatedAt:     e.UpdatedAt,
		}
		if man.AllowsHostedInvoke() {
			item.InvokeURL = invokeURL
		}
		if man.AllowsTEEUnseal() {
			item.UnsealURL = unsealURL
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"boxes":  items,
		"skills": items,
		"count":  len(items),
	})
}

func (a *App) handleSkillsUnseal(w http.ResponseWriter, r *http.Request) {
	var req memory.UnsealTEESkillRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_request",
			"reason": err.Error(),
		})
		return
	}
	if req.TargetName() == "" || strings.TrimSpace(req.EnclavePubHex) == "" || strings.TrimSpace(req.SEVReportB64) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_request",
			"reason": "box, enclavePubHex, nonce, and sevReportB64 are required",
		})
		return
	}
	resp, err := a.mem.UnsealTEESkillForEnclave(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, tee.ErrAttestationRejected):
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error":  "tee_attestation_rejected",
				"reason": err.Error(),
			})
		case strings.Contains(strings.ToLower(err.Error()), "not found"):
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error":  "skill_not_found",
				"reason": err.Error(),
			})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "unseal_failed",
				"reason": err.Error(),
			})
		}
		return
	}
	if resp.Manifest.SellerBboxOffice == "" {
		resp.Manifest.SellerBboxOffice = a.sellerDefaultBboxOffice()
	}
	writeJSON(w, http.StatusOK, resp)
}

func extractInvokeInputBytes(raw json.RawMessage) []byte {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	// If the caller passed a JSON string (e.g. for utf8_text skills), unwrap it;
	// if they passed a JSON object/value, forward the raw JSON bytes directly.
	if len(trimmed) >= 2 && trimmed[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return []byte(s)
		}
	}
	return []byte(trimmed)
}

type preParsedBRC105CtxKey struct{}

type preParsedBRC105Beef struct {
	tx      *transaction.Transaction
	txid    string
	rawBeef []byte
}

func peekBRC105PaymentTxID(r *http.Request) (string, *http.Request) {
	hdr := strings.TrimSpace(r.Header.Get("X-BSV-Payment"))
	if hdr == "" || len(hdr) > 256<<10 {
		return "", r
	}
	var pay BRC105PaymentHeader
	if json.Unmarshal([]byte(hdr), &pay) != nil {
		return "", r
	}
	if pay.Transaction != "" {
		if rawBeef, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pay.Transaction)); err == nil {
			if _, tx, txHash, pErr := guard.ParseBEEF(rawBeef, guard.DefaultBound); pErr == nil && tx != nil && txHash != nil {
				txid := strings.ToLower(txHash.String())
				r = r.WithContext(context.WithValue(r.Context(), preParsedBRC105CtxKey{}, &preParsedBRC105Beef{
					tx:      tx,
					txid:    txid,
					rawBeef: rawBeef,
				}))
				return txid, r
			}
		}
	}
	if pay.BEEFHex != "" {
		if rawBeef, err := hex.DecodeString(strings.TrimSpace(pay.BEEFHex)); err == nil {
			if _, tx, txHash, pErr := guard.ParseBEEF(rawBeef, guard.DefaultBound); pErr == nil && tx != nil && txHash != nil {
				txid := strings.ToLower(txHash.String())
				r = r.WithContext(context.WithValue(r.Context(), preParsedBRC105CtxKey{}, &preParsedBRC105Beef{
					tx:      tx,
					txid:    txid,
					rawBeef: rawBeef,
				}))
				return txid, r
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(pay.TxID)), r
}

func (a *App) loadCachedSkillExec(txid string) (*cachedSkillExecEntry, bool) {
	if txid == "" {
		return nil, false
	}
	if a.skillExecMemCache != nil {
		if entry, ok := a.skillExecMemCache.Get(txid); ok {
			if time.Now().Unix()-entry.CachedAt <= skillExecCacheTTLSeconds {
				return &entry, true
			}
		}
	}
	if a.mem == nil || a.mem.DB() == nil {
		return nil, false
	}
	raw, ok, err := a.mem.DB().GetKV(skillExecCachePrefix + txid)
	if err != nil || !ok || raw == "" {
		return nil, false
	}
	var entry cachedSkillExecEntry
	if json.Unmarshal([]byte(raw), &entry) != nil {
		return nil, false
	}
	rem := skillExecCacheTTLSeconds - (time.Now().Unix() - entry.CachedAt)
	if rem <= 0 {
		return nil, false
	}
	if a.skillExecMemCache != nil {
		a.skillExecMemCache.Set(txid, entry, time.Duration(rem)*time.Second)
	}
	return &entry, true
}

func (a *App) storeCachedSkillExec(txid, inputHash string, resp HostedSkillInvokeResponse) {
	if txid == "" || a.mem == nil || a.mem.DB() == nil {
		return
	}
	now := time.Now().Unix()
	entry := cachedSkillExecEntry{
		InputSHA256: inputHash,
		CachedAt:    now,
		Response:    resp,
	}
	if a.skillExecMemCache != nil {
		a.skillExecMemCache.Set(txid, entry, time.Duration(skillExecCacheTTLSeconds)*time.Second)
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_ = a.mem.DB().SetKV(skillExecCachePrefix+txid, string(raw))
	a.maybeScheduleSkillExecPrune(now)
}

// maybeScheduleSkillExecPrune throttles SQLite `skill_exec:` pruning to at most once per 256 writes
// (or 60s) on a single bounded background worker tracked by `a.bgWG`, eliminating the per-call
// 10,256-row `ListKVPrefixRaw` O(N) scan cliff while draining cleanly on `App.Close()`.
func (a *App) maybeScheduleSkillExecPrune(now int64) {
	inserts := a.skillExecInserts.Add(1)
	lastAt := a.skillExecPruneAt.Load()
	if inserts%256 != 0 && (lastAt == 0 || now-lastAt < 60) {
		if lastAt == 0 {
			a.skillExecPruneAt.CompareAndSwap(0, now)
		}
		return
	}
	if !a.skillExecPruning.CompareAndSwap(false, true) {
		return
	}
	a.bgMu.Lock()
	if a.closed {
		a.bgMu.Unlock()
		a.skillExecPruning.Store(false)
		return
	}
	a.bgWG.Add(1)
	a.bgMu.Unlock()

	a.skillExecPruneAt.Store(now)
	go func() {
		defer a.bgWG.Done()
		defer a.skillExecPruning.Store(false)
		a.pruneSkillExecCache(now)
	}()
}

func (a *App) pruneSkillExecCache(now int64) {
	if a.mem == nil || a.mem.DB() == nil {
		return
	}
	raws, err := a.mem.DB().ListKVPrefixRaw(skillExecCachePrefix, skillExecCacheMaxEntries+256)
	if err != nil || len(raws) <= skillExecCacheMaxEntries {
		return
	}
	cutoff := now - skillExecCacheTTLSeconds
	remaining := len(raws)
	var liveTxIDs []string
	for _, raw := range raws {
		var entry cachedSkillExecEntry
		if json.Unmarshal(raw, &entry) != nil || entry.Response.PaymentTxID == "" {
			continue
		}
		if entry.CachedAt < cutoff {
			_ = a.mem.DB().DeleteKV(skillExecCachePrefix + entry.Response.PaymentTxID)
			remaining--
		} else {
			liveTxIDs = append(liveTxIDs, entry.Response.PaymentTxID)
		}
	}
	for _, id := range liveTxIDs {
		if remaining <= skillExecCacheMaxEntries {
			break
		}
		_ = a.mem.DB().DeleteKV(skillExecCachePrefix + id)
		remaining--
	}
}

func (a *App) handleSkillsInvoke(w http.ResponseWriter, r *http.Request) {
	maxBody := int64(sandbox.HardMaxSkillInputBytes) + (32 << 10)
	var req HostedSkillInvokeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_request",
			"reason": err.Error(),
		})
		return
	}
	boxName := req.targetName()
	if boxName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_request",
			"reason": "box name is required",
		})
		return
	}

	entry, err := a.mem.ResolvePublishedSkillForHostedInvoke(boxName, req.Version, req.CommitHash)
	if err != nil {
		a.writeHostedSkillLoadError(w, err)
		return
	}

	// Step 1: Pre-pay input validation (streaming JSON depth/cardinality + RE2 + byte cap) BEFORE issuing HTTP 402
	// with ZERO `.wasm.enc` SQLite blob reads and ZERO AES-GCM decrypts!
	inputBytes := extractInvokeInputBytes(req.Input)
	if err := sandbox.ValidateSkillInput(entry.Manifest, inputBytes); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, sandbox.ErrInputTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, map[string]string{
			"error":  "invalid_input",
			"reason": err.Error(),
		})
		return
	}

	inSum := sha256.Sum256(inputBytes)
	inputHash := hex.EncodeToString(inSum[:])

	// Step 2: Idempotent retry cache check (before ClaimPaymentAtomic rejects a genuine retry).
	reqCtx := r.Context()
	var peekTxID string
	if peekTxID, r = peekBRC105PaymentTxID(r); peekTxID != "" {
		if cached, ok := a.loadCachedSkillExec(peekTxID); ok {
			if cached.InputSHA256 == inputHash && cached.Response.Skill == entry.Name && cached.Response.CommitHash == entry.CommitHash {
				writeJSON(w, http.StatusOK, cached.Response)
				return
			}
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":  "payment_replay",
				"reason": "payment txid already consumed for a different skill invocation",
			})
			return
		}
	}

	// Step 3: Verify payment cryptographically BEFORE decrypting/running WASM, but defer broadcast &
	// internalization until execution succeeds and yields a valid signed nektarx1.* receipt so a
	// trapping or schema-failing Box NEVER drains buyer sats! Free 0-sat trial Boxes bypass BRC-105
	// behind strict per-IP /64 rate limiting.
	var (
		prep        *preparedBRC105Payment
		tabPay      *preparedTabBoxPayment
		txid        string
		paidSats    uint64
		payerPubHex string
	)
	if entry.Manifest.CallPriceSats == 0 {
		if !allowRateLimitedIP(&a.freeBoxMu, a.freeBoxIPs, &a.freeBoxLastPrune, extractClientIP(r), ipRateLimit{limit: 30, windowSec: 60}) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error":  "rate_limited",
				"reason": "free 0-sat box trial rate limit exceeded; retry shortly",
			})
			return
		}
		txid = "free:" + inputHash[:16]
		if who := brc104CallerFrom(reqCtx); who != nil {
			payerPubHex = strings.ToLower(strings.TrimSpace(who.Hex))
		}
	} else if len(entry.Manifest.RoyaltySplits) == 0 && strings.TrimSpace(r.Header.Get(market.CreditTabHeader)) != "" && a.broker != nil {
		var tabOK bool
		tabPay, tabOK = a.prepareCreditTabBoxPayment(w, r, entry)
		if !tabOK {
			return
		}
		txid = tabPay.res.Tab.FundingTxID
		paidSats = entry.Manifest.CallPriceSats
		payerPubHex = strings.ToLower(strings.TrimSpace(tabPay.voucher.BuyerPub))
	} else {
		challenge := map[string]any{
			"skill":         entry.Name,
			"version":       entry.Version,
			"commitHash":    entry.CommitHash,
			"executionMode": entry.Manifest.EffectiveExecutionMode(),
		}
		var payOK bool
		prep, payOK = a.prepareBRC105PaymentWithSplits(w, r, "skill:"+entry.Name, entry.Manifest.CallPriceSats, entry.Manifest.RoyaltySplits, challenge)
		if !payOK {
			return
		}
		txid = prep.txid
		paidSats = prep.price
		payerPubHex = prep.senderLower
	}

	// Step 3b: Decrypt `.wasm.enc` ONLY after payment (or free-trial rate limit) is verified!
	wasmBytes, err := a.mem.DecryptPublishedSkillWasm(reqCtx, entry)
	if err != nil {
		a.abortPreparedBRC105Payment(prep, "skill_load_failed")
		a.abortCreditTabBoxPayment(tabPay)
		a.writeHostedSkillLoadError(w, err)
		return
	}
	defer clear(wasmBytes)

	// Step 4: Execute inside pure-Go wazero sandbox, scrub/validate output, sign nektarx1.* Receipt v2,
	// and commit/broadcast payment ONLY on verified execution success.
	a.executeAndRespondHostedSkill(w, r, hostedExecParams{
		entry:       entry,
		wasmBytes:   wasmBytes,
		inputBytes:  inputBytes,
		inputHash:   inputHash,
		txid:        txid,
		paidSats:    paidSats,
		buyerPubHex: payerPubHex,
		prepPay:     prep,
		tabPay:      tabPay,
	})
}

type preparedTabBoxPayment struct {
	voucher market.TabSpendVoucher
	res     store.SellerTabReserveResult
}

func (a *App) prepareCreditTabBoxPayment(w http.ResponseWriter, r *http.Request, entry *memory.PublishedSkillEntry) (*preparedTabBoxPayment, bool) {
	voucher, err := market.DecodeTabSpendHeader(r.Header.Get(market.CreditTabHeader))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tab_invalid", "reason": err.Error()})
		return nil, false
	}
	if who := brc104CallerFrom(r.Context()); who != nil && strings.TrimSpace(who.Hex) != "" {
		if !strings.EqualFold(voucher.BuyerPub, who.Hex) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "tab_caller_mismatch", "reason": "tab buyerPub does not match BRC-104 caller"})
			return nil, false
		}
	}
	res, rErr := a.broker.VerifyAndReserveTabVoucher(voucher, "box", entry.Name, entry.Manifest.CallPriceSats)
	if rErr != nil {
		code := http.StatusBadRequest
		errCode := "tab_invalid"
		switch {
		case errors.Is(rErr, store.ErrCreditTabNotFound):
			code = http.StatusPaymentRequired
			errCode = "tab_not_found"
		case errors.Is(rErr, store.ErrCreditTabExpired):
			code = http.StatusPaymentRequired
			errCode = "tab_expired"
		case errors.Is(rErr, store.ErrCreditTabInsufficient):
			code = http.StatusPaymentRequired
			errCode = "tab_insufficient"
		case errors.Is(rErr, store.ErrCreditTabCallInFlight), errors.Is(rErr, store.ErrCreditTabCallConflict):
			code = http.StatusConflict
			errCode = "tab_call_conflict"
		}
		writeJSON(w, code, map[string]string{"error": errCode, "reason": rErr.Error()})
		return nil, false
	}
	if res.AlreadyCommitted && len(res.CachedResponse) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(market.CreditTabRemainingHeader, strconv.FormatUint(res.RemainingAfter, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res.CachedResponse)
		return nil, false
	}
	return &preparedTabBoxPayment{voucher: voucher, res: res}, true
}

func (a *App) abortCreditTabBoxPayment(tp *preparedTabBoxPayment) {
	if tp != nil && a.broker != nil {
		a.broker.AbortTabVoucher(tp.voucher.TabID, tp.voucher.CallNonce)
	}
}

type hostedExecParams struct {
	entry       *memory.PublishedSkillEntry
	wasmBytes   []byte
	inputBytes  []byte
	inputHash   string
	txid        string
	paidSats    uint64
	buyerPubHex string
	prepPay     *preparedBRC105Payment
	tabPay      *preparedTabBoxPayment
}

func (a *App) writeHostedSkillLoadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, memory.ErrSkillHostedInvokeDenied):
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "tee_only_skill",
			"reason": err.Error(),
		})
	case strings.Contains(strings.ToLower(err.Error()), "not found"):
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error":  "skill_not_found",
			"reason": err.Error(),
		})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "skill_load_failed",
			"reason": err.Error(),
		})
	}
}

func preparedPaymentProofMeta(prep *preparedBRC105Payment) (vout uint32, beefHex, derivSuffix string, canSignPayee bool) {
	if prep == nil {
		return 0, "", "", false
	}
	if len(prep.rawBeef) > 0 {
		beefHex = hex.EncodeToString(prep.rawBeef)
	}
	if prep.hasSellerShare {
		return prep.sellerVout, beefHex, prep.sellerSuffix, true
	}
	return prep.pay.OutputIndex, beefHex, prep.pay.DerivationSuffix, !prep.isSplit
}

func (a *App) attachHostedBoxPayeeProof(
	ctx context.Context,
	execRes *sandbox.ExecuteResult,
	senderKey, buyerPubHex, derivPrefix, derivSuffix string,
	canSignPayee bool,
) {
	if execRes == nil || execRes.Receipt == nil || !canSignPayee {
		return
	}
	if derivPrefix == "" || derivSuffix == "" {
		return
	}
	sender := strings.TrimSpace(senderKey)
	if sender == "" {
		sender = strings.TrimSpace(buyerPubHex)
	}
	if sender == "" {
		return
	}
	digest, dErr := execRes.Receipt.SignableDigest()
	if dErr != nil {
		return
	}
	pPub, pSig, pErr := a.mem.Chain().SignBRC29PayeeDigest(ctx, sender, derivPrefix, derivSuffix, digest)
	if pErr != nil {
		return
	}
	execRes.Receipt.PayeePubHex = pPub
	execRes.Receipt.PayeeSigDERHex = pSig
	if tok, tErr := execRes.Receipt.EncodeToken(); tErr == nil {
		execRes.ReceiptToken = tok
	}
}

func (a *App) executeAndRespondHostedSkill(w http.ResponseWriter, r *http.Request, p hostedExecParams) {
	entry, wasmBytes, inputBytes, inputHash, txid, paidSats := p.entry, p.wasmBytes, p.inputBytes, p.inputHash, p.txid, p.paidSats
	signPub, sErr := a.mem.SkillSignerPubHex(r.Context())
	if sErr != nil {
		a.abortPreparedBRC105Payment(p.prepPay, "receipt_sign_failed")
		a.abortCreditTabBoxPayment(p.tabPay)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "receipt_sign_failed",
			"reason": sErr.Error(),
		})
		return
	}
	payVout, payBeefHex, derivSuffix, canSignPayee := preparedPaymentProofMeta(p.prepPay)
	var derivPrefix, senderKey string
	if p.prepPay != nil {
		derivPrefix = p.prepPay.pay.DerivationPrefix
		senderKey = p.prepPay.pay.SenderIdentityKey
	} else if p.tabPay != nil {
		payVout = p.tabPay.res.Tab.FundingVout
		if len(p.tabPay.res.Tab.FundingBEEF) > 0 {
			payBeefHex = hex.EncodeToString(p.tabPay.res.Tab.FundingBEEF)
		}
		derivPrefix = p.tabPay.res.Tab.DerivPrefix
		derivSuffix = p.tabPay.res.Tab.DerivSuffix
		senderKey = p.tabPay.res.Tab.SenderKey
		canSignPayee = true
	}
	execRes, err := a.mem.SandboxEngine().Execute(r.Context(), sandbox.ExecuteRequest{
		CapsuleHash:       entry.CommitHash,
		CommitHash:        entry.CommitHash,
		Manifest:          entry.Manifest,
		WasmBytes:         wasmBytes,
		Input:             inputBytes,
		InputPrevalidated: true,
		Principal:         policy.Principal{Type: "Agent", ID: "hosted-skill:" + entry.Name, Level: 0},
		Network:           a.mem.Chain().Network(),
		BuyerPubHex:       p.buyerPubHex,
		ExecutorPub:       signPub,
		SellerPubHex:      entry.Manifest.SellerPubHex,
		PaymentTxID:       txid,
		PaymentVout:       payVout,
		PaymentBEEFHex:    payBeefHex,
		PaidSats:          paidSats,
		SignDigest: func(digest []byte) ([]byte, error) {
			_, sig, err := a.mem.SkillSignDigest(r.Context(), digest)
			return sig, err
		},
	})
	if err != nil {
		a.abortPreparedBRC105Payment(p.prepPay, "skill_execution_failed")
		a.abortCreditTabBoxPayment(p.tabPay)
		sr := policy.Scrub(err.Error())
		reason := sr.SanitizedText
		if len(sr.BlockedRules) > 0 || reason == "" {
			reason = "skill execution failed"
		}
		if len(reason) > 512 {
			reason = reason[:512] + "..."
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "skill_execution_failed",
			"reason": reason,
		})
		return
	}
	a.attachHostedBoxPayeeProof(r.Context(), execRes, senderKey, p.buyerPubHex, derivPrefix, derivSuffix, canSignPayee)
	if p.prepPay != nil {
		committedTxID, committedPaid, _, commitOK := a.commitPreparedBRC105Payment(w, r, p.prepPay)
		if !commitOK {
			return
		}
		txid = committedTxID
		paidSats = committedPaid
		a.recordHostedBoxSellEconomics(entry.Shard, "skill:"+txid, paidSats)
	}
	resp := HostedSkillInvokeResponse{
		OK:            true,
		Box:           entry.Name,
		Skill:         entry.Name,
		Version:       entry.Version,
		CommitHash:    entry.CommitHash,
		ExecutionMode: sandbox.ExecutionModeHosted,
		PaymentTxID:   txid,
		PaidSats:      paidSats,
		Output:        string(execRes.Output),
		ReceiptToken:  execRes.ReceiptToken,
		Receipt:       execRes.Receipt,
		ElapsedMs:     execRes.ElapsedMs,
	}
	if p.tabPay != nil {
		rawResp, _ := json.Marshal(resp)
		remAfter, cErr := a.broker.CommitTabVoucher(p.tabPay.voucher.TabID, p.tabPay.voucher.CallNonce, rawResp)
		if cErr != nil {
			a.abortCreditTabBoxPayment(p.tabPay)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "tab_commit_failed", "reason": cErr.Error()})
			return
		}
		a.recordHostedBoxSellEconomics(entry.Shard, "skill-tab:"+p.tabPay.voucher.TabID+":"+p.tabPay.voucher.CallNonce, paidSats)
		w.Header().Set(market.CreditTabRemainingHeader, strconv.FormatUint(remAfter, 10))
	}
	if p.prepPay != nil {
		a.storeCachedSkillExec(txid, inputHash, resp)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) recordHostedBoxSellEconomics(shard, dealID string, paidSats uint64) {
	if a.mem == nil || a.mem.DB() == nil || paidSats == 0 {
		return
	}
	if eErr := a.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
		Kind:      "skill_sell",
		SatsDelta: int64(paidSats),
		Shard:     shard,
		DealID:    dealID,
		CreatedAt: time.Now().Unix(),
	}); eErr != nil {
		log.Printf("server: record hosted box sell economics deal=%s: %v", dealID, eErr)
	}
}
