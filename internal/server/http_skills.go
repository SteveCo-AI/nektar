package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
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
	// Primary Nektar Box routes
	mux.HandleFunc("GET /v1/boxes/catalog", a.handleSkillsCatalog)
	mux.HandleFunc("POST /v1/boxes/unseal", a.handleSkillsUnseal)
	mux.Handle("POST /v1/boxes/invoke", a.withBRC104Optional(http.HandlerFunc(a.handleSkillsInvoke)))
	// Backwards-compatible legacy aliases
	mux.HandleFunc("GET /v1/skills/catalog", a.handleSkillsCatalog)
	mux.HandleFunc("POST /v1/skills/unseal", a.handleSkillsUnseal)
	mux.Handle("POST /v1/skills/invoke", a.withBRC104Optional(http.HandlerFunc(a.handleSkillsInvoke)))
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

func peekBRC105PaymentTxID(r *http.Request) string {
	hdr := strings.TrimSpace(r.Header.Get("X-BSV-Payment"))
	if hdr == "" || len(hdr) > 256<<10 {
		return ""
	}
	var pay struct {
		TxID        string `json:"txid"`
		BEEFHex     string `json:"beefHex"`
		Transaction string `json:"transaction"`
	}
	if json.Unmarshal([]byte(hdr), &pay) != nil {
		return ""
	}
	if pay.Transaction != "" {
		if rawBeef, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pay.Transaction)); err == nil {
			if _, _, txHash, pErr := guard.ParseBEEF(rawBeef, guard.DefaultBound); pErr == nil && txHash != nil {
				return strings.ToLower(txHash.String())
			}
		}
	}
	if pay.BEEFHex != "" {
		if rawBeef, err := hex.DecodeString(strings.TrimSpace(pay.BEEFHex)); err == nil {
			if _, _, txHash, pErr := guard.ParseBEEF(rawBeef, guard.DefaultBound); pErr == nil && txHash != nil {
				return strings.ToLower(txHash.String())
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(pay.TxID))
}

func (a *App) loadCachedSkillExec(txid string) (*cachedSkillExecEntry, bool) {
	if txid == "" || a.mem == nil || a.mem.DB() == nil {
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
	if time.Now().Unix()-entry.CachedAt > skillExecCacheTTLSeconds {
		return nil, false
	}
	return &entry, true
}

func (a *App) storeCachedSkillExec(txid, inputHash string, resp HostedSkillInvokeResponse) {
	if txid == "" || a.mem == nil || a.mem.DB() == nil {
		return
	}
	now := time.Now().Unix()
	raw, err := json.Marshal(cachedSkillExecEntry{
		InputSHA256: inputHash,
		CachedAt:    now,
		Response:    resp,
	})
	if err != nil {
		return
	}
	_ = a.mem.DB().SetKV(skillExecCachePrefix+txid, string(raw))
	a.pruneSkillExecCache(now)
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
	if peekTxID := peekBRC105PaymentTxID(r); peekTxID != "" {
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
		if who := brc104CallerFrom(r.Context()); who != nil {
			payerPubHex = strings.ToLower(strings.TrimSpace(who.Hex))
		}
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
	wasmBytes, err := a.mem.DecryptPublishedSkillWasm(r.Context(), entry)
	if err != nil {
		a.abortPreparedBRC105Payment(prep, "skill_load_failed")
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
	})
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
	if prep.isSplit {
		return prep.sellerVout, beefHex, prep.sellerSuffix, prep.hasSellerShare
	}
	vout = prep.pay.OutputIndex
	if prep.tx != nil && len(prep.wantScript) > 0 {
		for i, out := range prep.tx.Outputs {
			if out != nil && out.LockingScript != nil && bytes.Equal(*out.LockingScript, prep.wantScript) {
				vout = uint32(i)
				break
			}
		}
	}
	return vout, beefHex, prep.pay.DerivationSuffix, true
}

func (a *App) attachHostedBoxPayeeProof(
	ctx context.Context,
	execRes *sandbox.ExecuteResult,
	prep *preparedBRC105Payment,
	buyerPubHex string,
	derivSuffix string,
	canSignPayee bool,
) {
	if execRes == nil || execRes.Receipt == nil || prep == nil || !canSignPayee {
		return
	}
	if prep.pay.DerivationPrefix == "" || derivSuffix == "" {
		return
	}
	senderKey := strings.TrimSpace(prep.pay.SenderIdentityKey)
	if senderKey == "" {
		senderKey = strings.TrimSpace(buyerPubHex)
	}
	if senderKey == "" {
		return
	}
	digest, dErr := execRes.Receipt.SignableDigest()
	if dErr != nil {
		return
	}
	pPub, pSig, pErr := a.mem.Chain().SignBRC29PayeeDigest(ctx, senderKey, prep.pay.DerivationPrefix, derivSuffix, digest)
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
	signPub, _, sErr := a.mem.SkillSignDigest(r.Context(), make([]byte, 32))
	if sErr != nil {
		a.abortPreparedBRC105Payment(p.prepPay, "receipt_sign_failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "receipt_sign_failed",
			"reason": sErr.Error(),
		})
		return
	}
	payVout, payBeefHex, derivSuffix, canSignPayee := preparedPaymentProofMeta(p.prepPay)
	execRes, err := a.mem.SandboxEngine().Execute(r.Context(), sandbox.ExecuteRequest{
		CapsuleHash:    entry.CommitHash,
		CommitHash:     entry.CommitHash,
		Manifest:       entry.Manifest,
		WasmBytes:      wasmBytes,
		Input:          inputBytes,
		Principal:      policy.Principal{Type: "Agent", ID: "hosted-skill:" + entry.Name, Level: 0},
		Network:        a.mem.Chain().Network(),
		BuyerPubHex:    p.buyerPubHex,
		ExecutorPub:    signPub,
		SellerPubHex:   entry.Manifest.SellerPubHex,
		PaymentTxID:    txid,
		PaymentVout:    payVout,
		PaymentBEEFHex: payBeefHex,
		PaidSats:       paidSats,
		SignDigest: func(digest []byte) ([]byte, error) {
			_, sig, err := a.mem.SkillSignDigest(r.Context(), digest)
			return sig, err
		},
	})
	if err != nil {
		a.abortPreparedBRC105Payment(p.prepPay, "skill_execution_failed")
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
	a.attachHostedBoxPayeeProof(r.Context(), execRes, p.prepPay, p.buyerPubHex, derivSuffix, canSignPayee)
	if p.prepPay != nil {
		committedTxID, committedPaid, _, commitOK := a.commitPreparedBRC105Payment(w, r, p.prepPay)
		if !commitOK {
			return
		}
		txid = committedTxID
		paidSats = committedPaid
		if a.mem.DB() != nil && paidSats > 0 {
			if eErr := a.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
				Kind:      "skill_sell",
				SatsDelta: int64(paidSats),
				Shard:     entry.Shard,
				DealID:    "skill:" + txid,
				CreatedAt: time.Now().Unix(),
			}); eErr != nil {
				log.Printf("server: record hosted box sell economics tx=%s: %v", txid, eErr)
			}
		}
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
	if p.prepPay != nil {
		a.storeCachedSkillExec(txid, inputHash, resp)
	}
	writeJSON(w, http.StatusOK, resp)
}
