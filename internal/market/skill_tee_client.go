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
	"net/http"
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

// CallTEESkill executes an encrypted Pay-Per-Call WASM skill exclusively inside the Buyer's
// AMD SEV-SNP enclave:
//  1. Fail-closed check that /dev/sev-guest (or explicit test SimulatorProvider) is active; NEVER falls back to unencrypted RAM.
//  2. Unseals K_wasm + .wasm once into EnclaveVault (ephemeral RAM ECDH + SEV-SNP attestation); subsequent calls need zero Seller contact.
//  3. Enforces anchored Go-RE2 InputRegex + byte limits BEFORE constructing any payment (0 sats on invalid input).
//  4. Builds a 2-output atomic BSV tx (Output 0: BRC-29 payment to SellerPub; Output 1: OP_FALSE OP_RETURN "nkr1" BRC-42 remittance),
//     synchronously broadcasts to ARC (plus mined confirmation above zeroConfMaxSats), AND requires tm_bbox Hub-ACK BEFORE wazero starts.
//  5. Executes cached Tier-0 WASM in enclave RAM, enforces Go-RE2 OutputRegex + PII scrub, and signs a hardware-quoted nektarx1.* Receipt v2.
func (b *Broker) CallTEESkill(ctx context.Context, req CallTEESkillRequest) (*CallTEESkillResult, error) {
	if b == nil || b.mem == nil || b.mem.Chain() == nil {
		return nil, errors.New("market: broker and chain port required for CallTEESkill")
	}
	skillName := strings.TrimSpace(req.Skill)
	if skillName == "" {
		return nil, errors.New("market: skill name is required")
	}
	prov := b.mem.TEEProvider()
	if prov == nil || !prov.Available() {
		return nil, tee.ErrTEENotAvailable
	}
	if err := b.checkBuyerTEEGates(); err != nil {
		return nil, err
	}

	vault, err := b.mem.EnclaveVault()
	if err != nil {
		return nil, err
	}

	man, commitHash, wasmBytes, err := b.resolveOrUnsealSkillInEnclave(ctx, prov, vault, req)
	if err != nil {
		return nil, err
	}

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

	return b.runAttestedEnclaveWasm(ctx, enclaveExecParams{
		prov:         prov,
		man:          man,
		commitHash:   commitHash,
		wasmBytes:    wasmBytes,
		input:        req.Input,
		payRes:       payRes,
		paymentMined: paymentMined,
	})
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

func (b *Broker) resolveOrUnsealSkillInEnclave(
	ctx context.Context,
	prov tee.Provider,
	vault *tee.EnclaveVault,
	req CallTEESkillRequest,
) (sandbox.SkillManifest, string, []byte, error) {
	if cached, wasm, ok := vault.LookupBundle(req.Skill, req.Version, req.CommitHash); ok {
		var man sandbox.SkillManifest
		if err := json.Unmarshal(cached.ManifestJSON, &man); err == nil {
			man.Normalize()
			if sandbox.VerifyManifest(man, wasm) == nil {
				return man, cached.CommitHash, wasm, nil
			}
		}
	}

	baseURL, err := b.resolveSkillSellerBaseURL(req)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}
	hc := b.httpClient
	if hc == nil {
		hc = core.SafeHTTPClientForNetwork(b.mem.Chain().Network(), 10*time.Second)
	}

	catMan, err := fetchVerifiedCatalogManifest(ctx, hc, baseURL, req.Skill, req.Version, req.CommitHash)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}

	nonce := randNonceHex()
	rd := tee.UnsealReportData(vault.EphemeralPubHex(), catMan.WasmSHA256, nonce)
	rawQuote, _, err := prov.GetRawQuote(rd)
	if err != nil {
		return sandbox.SkillManifest{}, "", nil, err
	}

	unsealReqBody, err := json.Marshal(memory.UnsealTEESkillRequest{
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
	uReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/skills/unseal", bytes.NewReader(unsealReqBody))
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

func fetchVerifiedCatalogManifest(
	ctx context.Context,
	hc *http.Client,
	baseURL, skillName, wantVer, wantCommit string,
) (sandbox.SkillManifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/skills/catalog", nil)
	if err != nil {
		return sandbox.SkillManifest{}, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return sandbox.SkillManifest{}, fmt.Errorf("market: fetch /v1/skills/catalog: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return sandbox.SkillManifest{}, fmt.Errorf("market: /v1/skills/catalog HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var cat struct {
		Skills []struct {
			Name       string                `json:"name"`
			Version    string                `json:"version"`
			CommitHash string                `json:"commitHash"`
			BboxOffice string                `json:"bboxOffice"`
			Manifest   sandbox.SkillManifest `json:"manifest"`
		} `json:"skills"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		return sandbox.SkillManifest{}, err
	}
	for _, item := range cat.Skills {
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
		if man.SellerBboxOffice == "" && item.BboxOffice != "" {
			man.SellerBboxOffice = item.BboxOffice
		}
		man.Normalize()
		if err := sandbox.VerifyManifestSignatureOnly(man); err != nil {
			return sandbox.SkillManifest{}, fmt.Errorf("market: catalog manifest signature invalid: %w", err)
		}
		return man, nil
	}
	return sandbox.SkillManifest{}, fmt.Errorf("market: skill %q (version=%q commit=%q) not found in seller catalog", skillName, wantVer, wantCommit)
}

func (b *Broker) resolveSkillSellerBaseURL(req CallTEESkillRequest) (string, error) {
	if u := strings.TrimRight(strings.TrimSpace(req.SellerURL), "/"); u != "" {
		return strings.TrimSuffix(u, "/v1/skills/unseal"), nil
	}
	if b.disc != nil {
		for _, peer := range b.disc.Peers() {
			for _, pk := range peer.Packs {
				if strings.EqualFold(pk.SkillName, req.Skill) && pk.SkillUnsealURL != "" {
					if req.Version != "" && pk.SkillVersion != "" && !strings.EqualFold(pk.SkillVersion, req.Version) {
						continue
					}
					return strings.TrimSuffix(strings.TrimRight(pk.SkillUnsealURL, "/"), "/v1/skills/unseal"), nil
				}
			}
		}
	}
	return "", fmt.Errorf("market: sellerUrl not provided and skill %q not discovered on active Overlay Hubs", req.Skill)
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

	sendRes, err := port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    sellerPub,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		Satoshis:         man.CallPriceSats,
		Description:      "TEE skill call: " + man.Name,
		Labels:           []string{"skill", "tee-call", man.Name},
		ExtraOutputs:     []*transaction.TransactionOutput{remitOut},
	})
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
		_ = b.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
			Kind:      "skill_buy",
			SatsDelta: -int64(man.CallPriceSats),
			Shard:     "skills",
			DealID:    "skill:" + sendRes.TxID,
			CreatedAt: time.Now().Unix(),
		})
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
