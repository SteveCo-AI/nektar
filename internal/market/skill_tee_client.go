package market

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/tee"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const skillRemitTTLSeconds = 7 * 86400

type skillRemittanceBboxPayload struct {
	Remittance    tee.SkillRemittance `json:"remittance"`
	AtomicBEEFHex string              `json:"atomicBeefHex"`
}

// CallTEESkillRequest configures one Buyer-side AMD SEV-SNP enclave invocation of an encrypted WASM skill.
type CallTEESkillRequest struct {
	SellerURL  string   `json:"sellerUrl,omitempty"`
	Skill      string   `json:"skill"`
	Version    string   `json:"version,omitempty"`
	CommitHash string   `json:"commitHash,omitempty"`
	Input      []byte   `json:"input"`
	MaxSats    uint64   `json:"maxSats,omitempty"`
	Domains    []string `json:"domains,omitempty"`
	HubHosts   []string `json:"hubHosts,omitempty"`
}

// CallTEESkillResult summarizes a completed Buyer-TEE WASM execution and its hardware-attested receipt.
type CallTEESkillResult struct {
	OK                bool                      `json:"ok"`
	Skill             string                    `json:"skill"`
	SkillVersion      string                    `json:"skillVersion"`
	CommitHash        string                    `json:"commitHash"`
	WasmSHA256        string                    `json:"wasmSha256"`
	ExecutionMode     string                    `json:"executionMode"`
	Output            string                    `json:"output"`
	OutputBase64      string                    `json:"outputBase64"`
	PaidSats          uint64                    `json:"paidSats"`
	PaymentTxID       string                    `json:"paymentTxid"`
	SellerPub         string                    `json:"sellerPub"`
	TEEScheme         string                    `json:"teeScheme"`
	TEEMeasurementHex string                    `json:"teeMeasurementHex"`
	ElapsedMs         int64                     `json:"elapsedMs"`
	Receipt           *sandbox.ExecutionReceipt `json:"receipt"`
	ReceiptToken      string                    `json:"receiptToken"`
}

// CallTEESkill executes a Pay-Per-Call WASM skill using the strongest mode allowed by both
// the Seller's signed SkillManifest v2 and this Buyer's hardware:
//   - Mode 3 (Buyer-TEE AMD SEV-SNP): when /dev/sev-guest (or test SimulatorProvider) is active AND
//     the manifest permits TEE unsealing (`tee-only` or `both`). Runs locally in encrypted RAM with
//     private inputs, offline-seller support, and atomic `nkr1` + `tm_bbox` settlement.
//   - Mode 2 (Seller-Hosted HTTP 402): when the manifest permits hosted execution (`hosted` or `both`)
//     and this Buyer has no SEV-SNP hardware (e.g. normal laptop). Pre-validates input locally, pays
//     over BRC-105 + BRC-29 HTTP 402, and verifies the Seller's signed `nektarx1.*` Receipt v2.
//   - Fail-closed: `tee-only` skills NEVER fall back to unencrypted RAM and return `tee.ErrTEENotAvailable`.
func (b *Broker) CallTEESkill(ctx context.Context, req CallTEESkillRequest) (*CallTEESkillResult, error) {
	if b == nil || b.mem == nil || b.mem.Chain() == nil {
		return nil, errors.New("market: broker and chain port required for CallTEESkill")
	}
	skillName := strings.TrimSpace(req.Skill)
	if skillName == "" {
		return nil, errors.New("market: skill name is required")
	}
	if err := b.checkBuyerTEEGates(); err != nil {
		return nil, err
	}

	prov := b.mem.TEEProvider()
	teeOK := prov != nil && prov.Available()

	// Fast path: if Buyer has SEV-SNP and this skill is already cached in EnclaveVault,
	// run offline Mode 3 with zero contact to the Seller!
	if teeOK {
		cachedSkill, err := b.lookupCachedEnclaveSkill(req)
		if err != nil {
			return nil, err
		}
		if cachedSkill != nil {
			return b.executeMode3TEESkill(ctx, prov, cachedSkill.man, cachedSkill.commitHash, cachedSkill.wasmBytes, req)
		}
	}

	baseURL, err := b.resolveSkillSellerBaseURL(req)
	if err != nil {
		if !teeOK {
			return nil, tee.ErrTEENotAvailable
		}
		return nil, err
	}
	hc := b.httpClient
	if hc == nil {
		hc = core.SafeHTTPClientForNetwork(b.mem.Chain().Network(), 10*time.Second)
	}
	catMan, catCommit, err := fetchVerifiedCatalogEntry(ctx, hc, baseURL, req.Skill, req.Version, req.CommitHash)
	if err != nil {
		return nil, err
	}

	// Prefer Mode 3 (Buyer-TEE) when both Buyer hardware and Seller manifest support it.
	if teeOK && catMan.AllowsTEEUnseal() {
		vault, err := b.mem.EnclaveVault()
		if err != nil {
			return nil, err
		}
		man, commitHash, wasmBytes, err := b.unsealSkillIntoEnclave(ctx, unsealSkillParams{
			hc:      hc,
			baseURL: baseURL,
			prov:    prov,
			vault:   vault,
			catMan:  catMan,
			req:     req,
		})
		if err != nil {
			return nil, err
		}
		return b.executeMode3TEESkill(ctx, prov, man, commitHash, wasmBytes, req)
	}

	// Mode 2 (Seller-Hosted HTTP 402): zero TEE hardware required, .wasm stays 100% blackbox on Seller.
	if catMan.AllowsHostedInvoke() {
		return b.callHostedSkillHTTP402(ctx, hc, baseURL, catMan, catCommit, req)
	}

	// Strict tee-only skill on a node without AMD SEV-SNP hardware -> fail closed!
	return nil, tee.ErrTEENotAvailable
}

func (b *Broker) executeMode3TEESkill(
	ctx context.Context,
	prov tee.Provider,
	man sandbox.SkillManifest,
	commitHash string,
	wasmBytes []byte,
	req CallTEESkillRequest,
) (*CallTEESkillResult, error) {
	// Pre-payment Input-Gate: invalid input spends 0 satoshis!
	if err := sandbox.ValidateSkillInput(man, req.Input); err != nil {
		return nil, err
	}
	if err := b.authorizeSkillPayment(man, req); err != nil {
		return nil, err
	}
	payRes, paymentMined, err := b.settleAtomicSkillPaymentBeforeExec(ctx, man, req)
	if err != nil {
		return nil, err
	}
	res, err := b.runAttestedEnclaveWasm(ctx, enclaveExecParams{
		prov:         prov,
		man:          man,
		commitHash:   commitHash,
		wasmBytes:    wasmBytes,
		input:        req.Input,
		payRes:       payRes,
		paymentMined: paymentMined,
	})
	if err != nil {
		return nil, err
	}
	res.ExecutionMode = sandbox.ExecutionModeTEEOnly
	return res, nil
}

func (b *Broker) checkBuyerTEEGates() error {
	if wd := b.Watchdog(); wd != nil {
		if err := wd.AllowAutonomousSpend(); err != nil {
			return err
		}
	}
	if b.engine != nil && b.engine.Policy() != nil {
		if kill, _, _, _, _, _, _ := b.engine.Policy().Snapshot(); kill { //nolint:contextcheck // external non-ctx dependency
			return errors.New("market: operator kill switch is engaged")
		}
	}
	return nil
}

func (b *Broker) authorizeSkillPayment(man sandbox.SkillManifest, req CallTEESkillRequest) error {
	if man.CallPriceSats == 0 {
		return errors.New("market: invalid manifest with callPriceSats=0")
	}
	if req.MaxSats > 0 && man.CallPriceSats > req.MaxSats {
		return fmt.Errorf("market: skill price %d sats exceeds maxSats cap %d sats", man.CallPriceSats, req.MaxSats)
	}
	sellerPub := man.SellerPubHex
	if sellerPub == "" {
		sellerPub = man.AuthorPubHex
	}
	if b.engine != nil && b.engine.Policy() != nil {
		doms := req.Domains
		if len(doms) == 0 {
			doms = []string{"skills"}
		}
		if err := b.engine.Policy().CanSpendForDomains(sellerPub, doms, man.CallPriceSats); err != nil { //nolint:contextcheck // external non-ctx dependency
			return err
		}
	}
	return nil
}

type cachedEnclaveSkill struct {
	man        sandbox.SkillManifest
	commitHash string
	wasmBytes  []byte
}

func (b *Broker) lookupCachedEnclaveSkill(req CallTEESkillRequest) (*cachedEnclaveSkill, error) {
	vault, err := b.mem.EnclaveVault()
	if err != nil {
		return nil, err
	}
	cached, wasmBytes, ok := vault.LookupBundle(req.Skill, req.Version, req.CommitHash)
	if !ok {
		return nil, nil
	}
	var man sandbox.SkillManifest
	if json.Unmarshal(cached.ManifestJSON, &man) == nil {
		man.Normalize()
		if sandbox.VerifyManifest(man, wasmBytes) == nil {
			return &cachedEnclaveSkill{man: man, commitHash: cached.CommitHash, wasmBytes: wasmBytes}, nil
		}
	}
	return nil, nil
}

type unsealSkillParams struct {
	hc      *http.Client
	baseURL string
	prov    tee.Provider
	vault   *tee.EnclaveVault
	catMan  sandbox.SkillManifest
	req     CallTEESkillRequest
}

func (b *Broker) unsealSkillIntoEnclave(
	ctx context.Context,
	p unsealSkillParams,
) (sandbox.SkillManifest, string, []byte, error) {
	hc, baseURL, prov, vault, catMan, req := p.hc, p.baseURL, p.prov, p.vault, p.catMan, p.req
	nonce := randNonceHex()
	rd := tee.UnsealReportData(vault.EphemeralPubHex(), catMan.WasmSHA256, nonce)
	rawQuote, _, err := prov.GetRawQuote(rd)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}

	unsealReqBody, err := json.Marshal(memory.UnsealTEESkillRequest{
		Box:           req.Skill,
		Skill:         req.Skill,
		Version:       req.Version,
		CommitHash:    req.CommitHash,
		EnclavePubHex: vault.EphemeralPubHex(),
		Nonce:         nonce,
		SEVReportB64:  base64.StdEncoding.EncodeToString(rawQuote),
	})
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}
	uReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/boxes/unseal", bytes.NewReader(unsealReqBody))
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}
	uReq.Header.Set("Content-Type", "application/json")
	uResp, err := hc.Do(uReq)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, fmt.Errorf("market: POST /v1/skills/unseal failed: %w", err)
	}
	defer uResp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(uResp.Body, 12<<20))
	if uResp.StatusCode != http.StatusOK {
		return sandbox.SkillManifest{}, "", nil, fmt.Errorf("market: /v1/skills/unseal HTTP %d: %s", uResp.StatusCode, strings.TrimSpace(string(rawResp)))
	}

	var parsed memory.UnsealTEESkillResponse
	if err := json.Unmarshal(rawResp, &parsed); err != nil || !parsed.OK {
		return sandbox.SkillManifest{}, "", nil, fmt.Errorf("market: decode /v1/skills/unseal response: %w", err)
	}
	wrappedKey, err := base64.StdEncoding.DecodeString(parsed.WrappedKeyB64)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, fmt.Errorf("market: invalid wrappedKeyB64: %w", err)
	}
	encWasm, err := base64.StdEncoding.DecodeString(parsed.EncryptedWasmB64)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, fmt.Errorf("market: invalid encryptedWasmB64: %w", err)
	}

	parsed.Manifest.Normalize()
	if err := verifyPinningConstraints(parsed.Manifest, parsed.CommitHash, req.Version, req.CommitHash); err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}
	plainWasm, err := vault.UnsealAndCache(parsed.Manifest.WasmSHA256, wrappedKey, encWasm)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}
	if err := sandbox.VerifyManifest(parsed.Manifest, plainWasm); err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}
	manJSON, _ := json.Marshal(parsed.Manifest)
	vault.StoreBundleMetadata(tee.CachedSkillBundle{
		SkillName:    parsed.Manifest.Name,
		Version:      parsed.Manifest.Version,
		CommitHash:   parsed.CommitHash,
		WasmSHA256:   parsed.Manifest.WasmSHA256,
		ManifestJSON: manJSON,
	})
	return parsed.Manifest, parsed.CommitHash, plainWasm, nil
}

func verifyPinningConstraints(man sandbox.SkillManifest, commitHash, wantVer, wantCommit string) error {
	if v := strings.TrimSpace(wantVer); v != "" && !strings.EqualFold(man.Version, v) {
		return fmt.Errorf("market: seller returned version %q, expected pinned %q", man.Version, v)
	}
	if c := strings.ToLower(strings.TrimSpace(wantCommit)); c != "" &&
		!strings.EqualFold(commitHash, c) && !strings.EqualFold(man.CommitHash, c) {
		return fmt.Errorf("market: seller returned commit %q, expected pinned %q", commitHash, c)
	}
	return nil
}

func fetchVerifiedCatalogEntry(
	ctx context.Context,
	hc *http.Client,
	baseURL, skillName, wantVer, wantCommit string,
) (sandbox.SkillManifest, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/boxes/catalog", nil)
	if err != nil {
		return sandbox.SkillManifest{}, "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return sandbox.SkillManifest{}, "", fmt.Errorf("market: fetch /v1/boxes/catalog: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return sandbox.SkillManifest{}, "", fmt.Errorf("market: /v1/boxes/catalog HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	type catalogEntry struct {
		Name       string                `json:"name"`
		Version    string                `json:"version"`
		CommitHash string                `json:"commitHash"`
		BboxOffice string                `json:"bboxOffice"`
		Manifest   sandbox.SkillManifest `json:"manifest"`
	}
	var cat struct {
		Boxes  []catalogEntry `json:"boxes"`
		Skills []catalogEntry `json:"skills"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		return sandbox.SkillManifest{}, "", err
	}
	entries := cat.Boxes
	if len(entries) == 0 {
		entries = cat.Skills
	}
	for _, item := range entries {
		if !strings.EqualFold(item.Name, skillName) {
			continue
		}
		if wantVer != "" && !strings.EqualFold(item.Version, wantVer) {
			continue
		}
		if wantCommit != "" && !strings.EqualFold(item.CommitHash, wantCommit) && !strings.EqualFold(item.Manifest.CommitHash, wantCommit) {
			continue
		}
		man := item.Manifest
		if err := sandbox.VerifyManifestSignatureOnly(man); err != nil {
			return sandbox.SkillManifest{}, "", fmt.Errorf("market: catalog manifest signature invalid: %w", err)
		}
		if man.SellerBboxOffice == "" && item.BboxOffice != "" {
			man.SellerBboxOffice = item.BboxOffice
		}
		man.Normalize()
		commit := item.CommitHash
		if commit == "" {
			commit = man.CommitHash
		}
		return man, commit, nil
	}
	return sandbox.SkillManifest{}, "", fmt.Errorf("market: skill %q (version=%q commit=%q) not found in seller catalog", skillName, wantVer, wantCommit)
}

type hostedSkillInvokePayload struct {
	Box        string          `json:"box"`
	Skill      string          `json:"skill,omitempty"`
	Version    string          `json:"version,omitempty"`
	CommitHash string          `json:"commitHash,omitempty"`
	Input      json.RawMessage `json:"input"`
}

type hostedSkillInvokeResp struct {
	OK            bool                      `json:"ok"`
	Skill         string                    `json:"skill"`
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

type hostedBRC105Header struct {
	TxID              string `json:"txid"`
	AmountSats        uint64 `json:"amountSats"`
	BEEFHex           string `json:"beefHex"`
	OutputIndex       uint32 `json:"outputIndex"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
}

func buildHostedInvokeInputJSON(raw []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && json.Valid(trimmed) && trimmed[0] == '{' {
		return json.RawMessage(trimmed)
	}
	quoted, _ := json.Marshal(string(raw))
	return json.RawMessage(quoted)
}

// callHostedSkillHTTP402 implements Mode 2 (Seller-Hosted HTTP 402):
// works on any normal laptop with zero TEE hardware while keeping the Seller's .wasm 100% blackbox.
func (b *Broker) callHostedSkillHTTP402(
	ctx context.Context,
	hc *http.Client,
	baseURL string,
	man sandbox.SkillManifest,
	commitHash string,
	req CallTEESkillRequest,
) (*CallTEESkillResult, error) {
	// 1. Pre-pay input validation locally (0 sats spent on invalid input).
	if err := sandbox.ValidateSkillInput(man, req.Input); err != nil {
		return nil, err
	}
	if err := b.authorizeSkillPayment(man, req); err != nil {
		return nil, err
	}

	reqBody, err := json.Marshal(hostedSkillInvokePayload{
		Box:        man.Name,
		Skill:      man.Name,
		Version:    man.Version,
		CommitHash: commitHash,
		Input:      buildHostedInvokeInputJSON(req.Input),
	})
	if err != nil {
		return nil, err
	}

	// 2. Probe POST /v1/boxes/invoke -> expect HTTP 402 with BRC-105 challenge headers.
	invokeURL := baseURL + "/v1/boxes/invoke"
	sellerPub, priceSats, err := probeHostedSkill402(ctx, hc, invokeURL, reqBody, man)
	if err != nil {
		return nil, err
	}

	// 3. Build & sign BRC-29 payment locally with NoSend=true (Paper 011 §10 / BRC-105 payee-broadcasts-once:
	// avoids double-broadcast latency and lets Buyer cleanly abort UTXO reservations if Seller fails).
	payHdrJSON, sendRes, err := b.buildHostedSkillBRC29Header(ctx, man, sellerPub, priceSats)
	if err != nil {
		return nil, err
	}

	// 4. Retry POST /v1/boxes/invoke with X-BSV-Payment header.
	parsed, statusCode, err := postHostedSkillWithPayment(ctx, hc, invokeURL, reqBody, payHdrJSON)
	if err != nil {
		// Only release inputs on definite pre-broadcast 4xx refusals; on 5xx/transport uncertainty,
		// mark submission_unknown so Monitor.UnFail reconciles without risking a double-spend.
		if statusCode >= 400 && statusCode < 500 {
			if aErr := b.mem.Chain().AbortNoSend(ctx, sendRes.TxID); aErr != nil {
				log.Printf("market: abort nosend hosted box payment tx=%s: %v", sendRes.TxID, aErr)
			}
		} else if eng := b.mem.Chain().Engine(); eng != nil {
			if uErr := eng.MarkSubmissionUnknown(ctx, sendRes.TxID); uErr != nil {
				log.Printf("market: mark uncertain hosted box payment tx=%s: %v", sendRes.TxID, uErr)
			}
		}
		return nil, err
	}
	if mErr := b.mem.Chain().MarkNoSendSubmitted(ctx, sendRes.TxID); mErr != nil {
		log.Printf("market: mark nosend hosted box payment submitted tx=%s: %v", sendRes.TxID, mErr)
	}

	// 5. Offline-verify the Seller's signed nektarx1.* Receipt v2 against our input, output, WASM hash & payment tx!
	verRec, err := verifyHostedInvokeReceipt(man, commitHash, req.Input, sendRes.TxID, priceSats, parsed)
	if err != nil {
		return nil, err
	}

	if b.engine != nil && b.engine.Policy() != nil {
		b.engine.Policy().RecordSpend(priceSats)
	}
	if b.mem.DB() != nil {
		if eErr := b.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
			Kind:      "skill_buy",
			SatsDelta: -int64(priceSats),
			Shard:     "skills",
			DealID:    "skill:" + sendRes.TxID,
			CreatedAt: time.Now().Unix(),
		}); eErr != nil {
			log.Printf("market: record hosted box buy economics tx=%s: %v", sendRes.TxID, eErr)
		}
	}

	outBytes := []byte(parsed.Output)
	return &CallTEESkillResult{
		OK:            true,
		Skill:         man.Name,
		SkillVersion:  man.Version,
		CommitHash:    commitHash,
		WasmSHA256:    man.WasmSHA256,
		ExecutionMode: sandbox.ExecutionModeHosted,
		Output:        parsed.Output,
		OutputBase64:  base64.StdEncoding.EncodeToString(outBytes),
		PaidSats:      priceSats,
		PaymentTxID:   sendRes.TxID,
		SellerPub:     sellerPub,
		ElapsedMs:     parsed.ElapsedMs,
		Receipt:       verRec,
		ReceiptToken:  parsed.ReceiptToken,
	}, nil
}

func probeHostedSkill402(
	ctx context.Context,
	hc *http.Client,
	invokeURL string,
	reqBody []byte,
	man sandbox.SkillManifest,
) (sellerPub string, priceSats uint64, err error) {
	probeReq, err := http.NewRequestWithContext(ctx, http.MethodPost, invokeURL, bytes.NewReader(reqBody))
	if err != nil {
		return "", 0, err
	}
	probeReq.Header.Set("Content-Type", "application/json")
	probeResp, err := hc.Do(probeReq)
	if err != nil {
		return "", 0, fmt.Errorf("market: probe POST /v1/skills/invoke: %w", err)
	}
	defer probeResp.Body.Close()
	probeRaw, _ := io.ReadAll(io.LimitReader(probeResp.Body, 256<<10))
	if probeResp.StatusCode != http.StatusPaymentRequired {
		return "", 0, fmt.Errorf("market: expected HTTP 402 from /v1/skills/invoke, got %d: %s",
			probeResp.StatusCode, strings.TrimSpace(string(probeRaw)))
	}
	reqSatsStr := strings.TrimSpace(probeResp.Header.Get("X-BSV-Payment-Satoshis-Required"))
	reqSats, pErr := strconv.ParseUint(reqSatsStr, 10, 64)
	if pErr != nil || reqSats == 0 {
		return "", 0, fmt.Errorf("market: invalid 402 X-BSV-Payment-Satoshis-Required %q", reqSatsStr)
	}
	if reqSats > man.CallPriceSats {
		return "", 0, fmt.Errorf("market: seller 402 demanded %d sats > signed manifest price %d sats", reqSats, man.CallPriceSats)
	}
	wantSeller := strings.ToLower(strings.TrimSpace(man.SellerPubHex))
	if wantSeller == "" {
		wantSeller = strings.ToLower(strings.TrimSpace(man.AuthorPubHex))
	}
	hdrSeller := strings.ToLower(strings.TrimSpace(probeResp.Header.Get("X-BSV-Payment-Identity")))
	if hdrSeller != "" && wantSeller != "" && hdrSeller != wantSeller {
		return "", 0, fmt.Errorf("market: 402 payee identity %s != signed manifest sellerPub %s", hdrSeller, wantSeller)
	}
	return wantSeller, reqSats, nil
}

func (b *Broker) buildHostedSkillBRC29Header(
	ctx context.Context,
	man sandbox.SkillManifest,
	sellerPub string,
	priceSats uint64,
) (string, *nwallet.SendResult, error) {
	port := b.mem.Chain()
	var prefRaw, suffRaw [12]byte
	if _, err := rand.Read(prefRaw[:]); err != nil {
		return "", nil, err
	}
	if _, err := rand.Read(suffRaw[:]); err != nil {
		return "", nil, err
	}
	prefixB64 := base64.StdEncoding.EncodeToString(prefRaw[:])
	suffixB64 := base64.StdEncoding.EncodeToString(suffRaw[:])

	b.skillPayMu.Lock()
	sendRes, err := port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    sellerPub,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		Satoshis:         priceSats,
		NoSend:           true,
		Description:      "Hosted skill call: " + man.Name,
		Labels:           []string{"skill", "hosted-call", man.Name},
	})
	b.skillPayMu.Unlock()
	if err != nil {
		return "", nil, fmt.Errorf("market: build/send hosted skill BRC-29 payment: %w", err)
	}
	beefHex := sendRes.BEEFHex
	if beefHex == "" && len(sendRes.BEEF) > 0 {
		beefHex = hex.EncodeToString(sendRes.BEEF)
	}
	if beefHex == "" && sendRes.Tx != nil {
		if ab, abErr := nwallet.SafeAtomicBEEF(sendRes.Tx); abErr == nil {
			beefHex = hex.EncodeToString(ab)
		}
	}
	hdrBytes, err := json.Marshal(hostedBRC105Header{
		TxID:              sendRes.TxID,
		AmountSats:        priceSats,
		BEEFHex:           beefHex,
		OutputIndex:       sendRes.OutputIndex,
		DerivationPrefix:  prefixB64,
		DerivationSuffix:  suffixB64,
		SenderIdentityKey: port.IdentityPubHex(),
	})
	if err != nil {
		return "", nil, err
	}
	return string(hdrBytes), sendRes, nil
}

func postHostedSkillWithPayment(
	ctx context.Context,
	hc *http.Client,
	invokeURL string,
	reqBody []byte,
	payHdrJSON string,
) (*hostedSkillInvokeResp, int, error) {
	paidReq, err := http.NewRequestWithContext(ctx, http.MethodPost, invokeURL, bytes.NewReader(reqBody))
	if err != nil {
		return nil, 0, err
	}
	paidReq.Header.Set("Content-Type", "application/json")
	paidReq.Header.Set("X-BSV-Payment", payHdrJSON)
	paidResp, err := hc.Do(paidReq)
	if err != nil {
		return nil, 0, fmt.Errorf("market: paid POST /v1/skills/invoke: %w", err)
	}
	defer paidResp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(paidResp.Body, 2<<20))
	if paidResp.StatusCode != http.StatusOK {
		return nil, paidResp.StatusCode, fmt.Errorf("market: paid /v1/skills/invoke HTTP %d: %s", paidResp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	var parsed hostedSkillInvokeResp
	if err := json.Unmarshal(rawResp, &parsed); err != nil || !parsed.OK {
		return nil, paidResp.StatusCode, fmt.Errorf("market: decode /v1/skills/invoke response: %w", err)
	}
	return &parsed, paidResp.StatusCode, nil
}

func verifyHostedInvokeReceipt(
	man sandbox.SkillManifest,
	commitHash string,
	inputBytes []byte,
	wantTxID string,
	wantSats uint64,
	parsed *hostedSkillInvokeResp,
) (*sandbox.ExecutionReceipt, error) {
	if strings.TrimSpace(parsed.ReceiptToken) == "" {
		return nil, errors.New("market: seller omitted signed nektarx1.* receipt")
	}
	rec, err := sandbox.VerifyExecutionReceipt(parsed.ReceiptToken)
	if err != nil {
		return nil, fmt.Errorf("market: invalid seller nektarx1.* receipt: %w", err)
	}
	if !strings.EqualFold(rec.ExecutorPubHex, man.AuthorPubHex) {
		return nil, fmt.Errorf("market: receipt executorPub %s != manifest authorPub %s", rec.ExecutorPubHex, man.AuthorPubHex)
	}
	if !strings.EqualFold(rec.WasmSHA256, man.WasmSHA256) {
		return nil, fmt.Errorf("market: receipt wasmSha256 %s != manifest %s", rec.WasmSHA256, man.WasmSHA256)
	}
	inSum := sha256.Sum256(inputBytes)
	outSum := sha256.Sum256([]byte(parsed.Output))
	if !strings.EqualFold(rec.InputSHA256, hex.EncodeToString(inSum[:])) {
		return nil, errors.New("market: receipt inputSha256 does not match request input")
	}
	if !strings.EqualFold(rec.OutputSHA256, hex.EncodeToString(outSum[:])) {
		return nil, errors.New("market: receipt outputSha256 does not match returned output")
	}
	if !strings.EqualFold(rec.PaymentTxID, wantTxID) {
		return nil, fmt.Errorf("market: receipt paymentTxid %s != %s", rec.PaymentTxID, wantTxID)
	}
	if rec.PaidSats < wantSats {
		return nil, fmt.Errorf("market: receipt paidSats %d < %d", rec.PaidSats, wantSats)
	}
	if commitHash != "" && rec.CommitHash != "" && !strings.EqualFold(rec.CommitHash, commitHash) {
		return nil, fmt.Errorf("market: receipt commitHash %s != %s", rec.CommitHash, commitHash)
	}
	return rec, nil
}

func trimBoxEndpointSuffix(u string) string {
	for _, suf := range []string{"/v1/boxes/unseal", "/v1/boxes/invoke", "/v1/skills/unseal", "/v1/skills/invoke"} {
		u = strings.TrimSuffix(u, suf)
	}
	return u
}

func (b *Broker) resolveSkillSellerBaseURL(req CallTEESkillRequest) (string, error) {
	if u := strings.TrimRight(strings.TrimSpace(req.SellerURL), "/"); u != "" {
		return trimBoxEndpointSuffix(u), nil
	}
	if b.disc != nil {
		for _, peer := range b.disc.Peers() {
			for _, pk := range peer.Packs {
				if strings.EqualFold(pk.SkillName, req.Skill) && pk.SkillUnsealURL != "" {
					if req.Version != "" && pk.SkillVersion != "" && !strings.EqualFold(pk.SkillVersion, req.Version) {
						continue
					}
					return trimBoxEndpointSuffix(strings.TrimRight(pk.SkillUnsealURL, "/")), nil
				}
			}
		}
	}
	return "", fmt.Errorf("market: sellerUrl not provided and box %q not discovered on active Overlay Hubs", req.Skill)
}

func randomBRC29PairB64() (string, string, error) {
	var b1, b2 [16]byte
	if _, err := rand.Read(b1[:]); err != nil {
		return "", "", err
	}
	if _, err := rand.Read(b2[:]); err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(b1[:]), base64.StdEncoding.EncodeToString(b2[:]), nil
}

func (b *Broker) settleAtomicSkillPaymentBeforeExec(
	ctx context.Context,
	man sandbox.SkillManifest,
	req CallTEESkillRequest,
) (*nwallet.SendResult, bool, error) {
	port := b.mem.Chain()
	sellerPub := man.SellerPubHex
	if sellerPub == "" {
		sellerPub = man.AuthorPubHex
	}
	prefixB64, suffixB64, err := randomBRC29PairB64()
	if err != nil {
		return nil, false, err
	}
	buyerPub := port.IdentityPubHex()

	remit := tee.SkillRemittance{
		Version:          1,
		SkillName:        man.Name,
		WasmSHA256:       man.WasmSHA256,
		OutputIndex:      0,
		AmountSats:       man.CallPriceSats,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		SenderPubHex:     buyerPub,
	}
	remitOut, err := tee.BuildAtomicRemitOutput(ctx, port.WalletInterface(), sellerPub, remit)
	if err != nil {
		return nil, false, err
	}

	// Serialize local UTXO coin-selection + change-write across concurrent CallTEESkill bursts
	// so single-UTXO buyers chain change outputs cleanly while tm_bbox & wazero stay parallel.
	b.skillPayMu.Lock()
	sendRes, err := port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    sellerPub,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		Satoshis:         man.CallPriceSats,
		Description:      "TEE skill call: " + man.Name,
		Labels:           []string{"skill", "tee-call", man.Name},
		ExtraOutputs:     []*transaction.TransactionOutput{remitOut},
	})
	b.skillPayMu.Unlock()
	if err != nil {
		return nil, false, fmt.Errorf("market: build/send skill BRC-29 payment: %w", err)
	}
	remit.PaymentTxID = sendRes.TxID
	remit.OutputIndex = sendRes.OutputIndex

	// Step 2a: Synchronous ARC broadcast (including all unmined ancestors) BEFORE wazero!
	if sendRes.Tx != nil {
		if err := port.RelayExternalTx(ctx, sendRes.Tx); err != nil {
			return nil, false, fmt.Errorf("market: synchronous ARC payment broadcast failed before execution: %w", err)
		}
	}

	paymentMined := sendRes.Tx != nil && sendRes.Tx.MerklePath != nil
	if port.Network() != "memory" && man.ZeroConfMaxSats > 0 && man.CallPriceSats > man.ZeroConfMaxSats && !paymentMined {
		if err := b.waitSkillPaymentMined(ctx, sendRes.Tx); err != nil {
			return nil, false, fmt.Errorf("market: skill payment %s (%d > zeroConfMax %d) awaiting block confirmation: %w",
				sendRes.TxID, man.CallPriceSats, man.ZeroConfMaxSats, err)
		}
		paymentMined = true
	}

	// Step 2b: Mandatory tm_bbox Hub-ACK BEFORE wazero starts!
	// Even though Output 1 already carries the atomic OP_RETURN "nkr1" backup on-chain,
	// we strictly refuse to execute wazero if the host blocks tm_bbox delivery to the Overlay Hub.
	bboxRecipient := man.SellerBboxPubHex
	if bboxRecipient == "" {
		bboxRecipient = sellerPub
	}
	if err := b.deliverSkillRemittanceToBbox(ctx, bboxRecipient, man.SellerBboxOffice, remit, sendRes, req.HubHosts); err != nil {
		return nil, false, fmt.Errorf("market: mandatory tm_bbox remittance ACK failed before execution: %w", err)
	}

	if b.engine != nil && b.engine.Policy() != nil {
		b.engine.Policy().RecordSpend(man.CallPriceSats)
	}
	if b.mem.DB() != nil {
		if eErr := b.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
			Kind:      "skill_buy",
			SatsDelta: -int64(man.CallPriceSats),
			Shard:     "skills",
			DealID:    "skill:" + sendRes.TxID,
			CreatedAt: time.Now().Unix(),
		}); eErr != nil {
			log.Printf("market: record tee box buy economics tx=%s: %v", sendRes.TxID, eErr)
		}
	}
	return sendRes, paymentMined, nil
}

func (b *Broker) waitSkillPaymentMined(ctx context.Context, tx *transaction.Transaction) error {
	if tx == nil {
		return errors.New("nil payment transaction")
	}
	txid := tx.TxID().String()
	deadline := time.Now().Add(30 * time.Second)
	for {
		mp, _, ok, err := b.mem.Chain().ProofChecked(ctx, txid)
		if err == nil && ok && mp != nil {
			tx.MerklePath = mp
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for mined proof")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (b *Broker) deliverSkillRemittanceToBbox(
	ctx context.Context,
	sellerPub, sellerOffice string,
	remit tee.SkillRemittance,
	sendRes *nwallet.SendResult,
	explicitHosts []string,
) error {
	var hosts []string
	seen := make(map[string]bool)
	addHost := func(h string) {
		h = strings.TrimRight(strings.TrimSpace(h), "/")
		if h != "" && !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	for _, h := range explicitHosts {
		addHost(h)
	}
	var active []string
	if b.disc != nil {
		active = b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	}
	for _, h := range b.peerBboxHosts(ctx, sellerPub, active) {
		addHost(h)
	}
	if len(hosts) == 0 {
		return errors.New("no reachable Overlay Hub configured for mandatory tm_bbox skill remittance delivery")
	}

	beefHex := sendRes.BEEFHex
	if beefHex == "" && len(sendRes.BEEF) > 0 {
		beefHex = hex.EncodeToString(sendRes.BEEF)
	}
	if beefHex == "" && sendRes.Tx != nil {
		if ab, err := nwallet.SafeAtomicBEEF(sendRes.Tx); err == nil {
			beefHex = hex.EncodeToString(ab)
		}
	}
	bodyRaw, err := json.Marshal(skillRemittanceBboxPayload{
		Remittance:    remit,
		AtomicBEEFHex: beefHex,
	})
	if err != nil {
		return err
	}
	office := sellerOffice
	if strings.TrimSpace(office) == "" {
		office = b.PrimaryBboxOffice()
	}
	return b.sendBboxCarrierMessage(ctx, bboxSendInput{
		Hosts:        hosts,
		Office:       office,
		RecipientPub: sellerPub,
		DealID:       "skill:" + sendRes.TxID,
		Kind:         "skill_remit",
		NowTS:        time.Now().Unix(),
		TTLSeconds:   skillRemitTTLSeconds,
		BodyRaw:      bodyRaw,
	})
}

type enclaveExecParams struct {
	prov         tee.Provider
	man          sandbox.SkillManifest
	commitHash   string
	wasmBytes    []byte
	input        []byte
	payRes       *nwallet.SendResult
	paymentMined bool
}

func (b *Broker) runAttestedEnclaveWasm(ctx context.Context, p enclaveExecParams) (*CallTEESkillResult, error) {
	port := b.mem.Chain()
	sellerPub := p.man.SellerPubHex
	if sellerPub == "" {
		sellerPub = p.man.AuthorPubHex
	}
	// 1. Run deterministic Tier-0 WASM in enclave RAM (without signing receipt until SEV-SNP quote binds outputSha256).
	execRes, err := b.mem.SandboxEngine().Execute(ctx, sandbox.ExecuteRequest{
		CapsuleHash:  p.commitHash,
		CommitHash:   p.commitHash,
		Manifest:     p.man,
		WasmBytes:    p.wasmBytes,
		Input:        p.input,
		Principal:    policy.Principal{Type: "Agent", ID: "tee-skill:" + p.man.Name, Level: 0},
		SellerPubHex: sellerPub,
		PaymentTxID:  p.payRes.TxID,
		PaidSats:     p.man.CallPriceSats,
		PaymentMined: p.paymentMined,
	})
	if err != nil {
		return nil, err
	}

	inSum := sha256.Sum256(p.input)
	outSum := sha256.Sum256(execRes.Output)
	inHex := hex.EncodeToString(inSum[:])
	outHex := hex.EncodeToString(outSum[:])

	// 2. Hardware SEV-SNP quote binding (skill, wasmSha256, inputSha256, outputSha256, paymentTxid)!
	execRD := tee.ExecReceiptReportData(p.man.Name, p.man.WasmSHA256, inHex, outHex, p.payRes.TxID)
	rawExecQuote, measHex, err := p.prov.GetRawQuote(execRD)
	if err != nil {
		return nil, fmt.Errorf("market: generate execution SEV-SNP quote: %w", err)
	}

	execSignPub := strings.ToLower(port.IdentityPubHex())
	if sp, spErr := port.SigningPubKey(ctx); spErr == nil && sp != nil {
		execSignPub = strings.ToLower(hex.EncodeToString(sp.Compressed()))
	}

	manHash, _ := p.man.ManifestSHA256Hex()
	rec := sandbox.ExecutionReceipt{
		Version:           2,
		CapsuleHash:       p.commitHash,
		SkillName:         p.man.Name,
		SkillVersion:      p.man.Version,
		CommitHash:        p.commitHash,
		WasmSHA256:        p.man.WasmSHA256,
		ManifestSHA256:    manHash,
		InputSHA256:       inHex,
		OutputSHA256:      outHex,
		Tier:              0,
		PaymentTxID:       strings.ToLower(p.payRes.TxID),
		PaidSats:          p.man.CallPriceSats,
		PaymentMined:      p.paymentMined,
		SellerPubHex:      strings.ToLower(sellerPub),
		TEEScheme:         p.prov.Scheme(),
		TEEMeasurementHex: measHex,
		TEEReportB64:      base64.StdEncoding.EncodeToString(rawExecQuote),
		ElapsedMs:         execRes.ElapsedMs,
		Timestamp:         time.Now().Unix(),
		ExecutorPubHex:    execSignPub,
	}
	digest, err := rec.SignableDigest()
	if err != nil {
		return nil, err
	}
	sig, err := port.SignDigest(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("market: sign execution receipt: %w", err)
	}
	rec.SignatureDERHex = hex.EncodeToString(sig)
	tok, err := rec.EncodeToken()
	if err != nil {
		return nil, err
	}
	// Self-verify signed receipt token fail-closed before returning!
	if _, err := sandbox.VerifyExecutionReceipt(tok); err != nil {
		return nil, err
	}
	return &CallTEESkillResult{
		OK:                true,
		Skill:             p.man.Name,
		SkillVersion:      p.man.Version,
		CommitHash:        p.commitHash,
		WasmSHA256:        p.man.WasmSHA256,
		Output:            string(execRes.Output),
		OutputBase64:      base64.StdEncoding.EncodeToString(execRes.Output),
		PaidSats:          p.man.CallPriceSats,
		PaymentTxID:       p.payRes.TxID,
		SellerPub:         sellerPub,
		TEEScheme:         p.prov.Scheme(),
		TEEMeasurementHex: measHex,
		ElapsedMs:         execRes.ElapsedMs,
		Receipt:           &rec,
		ReceiptToken:      tok,
	}, nil
}
