package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
	"github.com/kryptokrates/nektar/internal/zk"
)

const (
	brc100SessionKVKey = "brc100_ui_session_v1"
	zkPolicyKVKey      = "zk_policy_v1"
)

type brc100SessionRecord struct {
	Provider        string `json:"provider,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	DesktopProbed   bool   `json:"desktopProbed,omitempty"`
	WalletNetwork   string `json:"walletNetwork,omitempty"`
	IdentityPubKey  string `json:"identityPubKey,omitempty"`
	Disconnected    bool   `json:"disconnected,omitempty"`
	LastConnectedAt int64  `json:"lastConnectedAt,omitempty"`
}

// Brc100WalletState mirrors ui/lib/custodyZk.ts for the dashboard HeaderBar and WalletSheet.
type Brc100WalletState struct {
	CustodyMode     string  `json:"custodyMode"`
	Connected       bool    `json:"connected"`
	Provider        *string `json:"provider"`
	Endpoint        string  `json:"endpoint"`
	IdentityPubKey  *string `json:"identityPubKey"`
	WalletNetwork   *string `json:"walletNetwork"`
	NetworkMatched  bool    `json:"networkMatched"`
	ReadOnlySats    uint64  `json:"readOnlySats"`
	ConfirmedSats   uint64  `json:"confirmedSats"`
	LastConnectedAt *int64  `json:"lastConnectedAt,omitempty"`
}

// Gear1PlonkStatus reports experimental BN254 PLONK universal SRS readiness and audit posture.
type Gear1PlonkStatus struct {
	Experimental   bool     `json:"experimental"`
	Enabled        bool     `json:"enabled"`
	Scheme         string   `json:"scheme"`
	SRSMode        string   `json:"srsMode"`
	SRSSha256      string   `json:"srsSha256"`
	Circuits       []string `json:"circuits"`
	MainnetAllowed bool     `json:"mainnetAllowed"`
	AuditStatus    string   `json:"auditStatus"`
}

// Gear2Groth16Status reports experimental 5-input BN254 Groth16 ceremony readiness for NektarGrothClaim.
type Gear2Groth16Status struct {
	Experimental         bool   `json:"experimental"`
	Enabled              bool   `json:"enabled"`
	Scheme               string `json:"scheme"`
	VKMode               string `json:"vkMode"`
	CeremonyContributors int    `json:"ceremonyContributors"`
	RequiredContributors int    `json:"requiredContributors"`
	CovenantName         string `json:"covenantName"`
	MainnetAllowed       bool   `json:"mainnetAllowed"`
	AuditStatus          string `json:"auditStatus"`
}

// DashboardZKReadiness merges raw zk.Status fields with experimental opt-in & Gear 1 / Gear 2 audit-gate metadata.
type DashboardZKReadiness struct {
	Network                    string             `json:"network"`
	Experimental               bool               `json:"experimental"`
	Enabled                    bool               `json:"enabled"`
	SRSProvenance              string             `json:"srsProvenance,omitempty"`
	SRSSynthetic               bool               `json:"srsSynthetic"`
	Groth16Production          bool               `json:"groth16Production"`
	CompiledCircuits           []string           `json:"compiledCircuits,omitempty"`
	CacheDir                   string             `json:"cacheDir,omitempty"`
	ExternalAuditCompleted     bool               `json:"externalAuditCompleted"`
	RequireAuditedProductionZK bool               `json:"requireAuditedProductionZk"`
	Gear1Plonk                 Gear1PlonkStatus   `json:"gear1Plonk"`
	Gear2Groth16               Gear2Groth16Status `json:"gear2Groth16"`
}

// VerifyZKAttestation is the evaluated ZK attestation metadata returned to ReceiptXRay.
type VerifyZKAttestation struct {
	ZKTier               string `json:"zkTier"`
	ZKScheme             string `json:"zkScheme"`
	ZKCircuitID          string `json:"zkCircuitId"`
	ZKProofCommit        string `json:"zkProofCommit"`
	KeysetMode           string `json:"keysetMode"`
	AuditStatus          string `json:"auditStatus"`
	CeremonyContributors int    `json:"ceremonyContributors,omitempty"`
	RequiredContributors int    `json:"requiredContributors,omitempty"`
	CovenantName         string `json:"covenantName,omitempty"`
	ZKAttested           bool   `json:"zkAttested"`
	Experimental         bool   `json:"experimental"`
	MainnetEligible      bool   `json:"mainnetEligible"`
	PolicyAllowed        bool   `json:"policyAllowed"`
	TrustQualifier       string `json:"trustQualifier"`
	PolicyNote           string `json:"policyNote"`
}

type zkPolicyRecord struct {
	ExperimentalZKEnabled      *bool `json:"experimentalZkEnabled,omitempty"`
	RequireAuditedProductionZK *bool `json:"requireAuditedProductionZk,omitempty"`
}

func normalizeBrcNet(net string) string {
	low := strings.ToLower(strings.TrimSpace(net))
	if low == "main" || low == "mainnet" {
		return "main"
	}
	return "testnet"
}

func isLoopbackEndpointURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func (a *App) loadBrc100Session() brc100SessionRecord {
	var rec brc100SessionRecord
	if a.mem == nil || a.mem.DB() == nil {
		return rec
	}
	_, _ = a.mem.DB().GetJSON(brc100SessionKVKey, &rec)
	return rec
}

func (a *App) saveBrc100Session(rec brc100SessionRecord) error {
	if a.mem == nil || a.mem.DB() == nil {
		return nil
	}
	return a.mem.DB().SetJSON(brc100SessionKVKey, rec)
}

const brc100DesktopProbeTTL = 2 * time.Second

// refreshDesktopBrc100Session re-probes a connected local BRC-100 desktop wallet (BSV Desktop /
// Metanet Desktop) so switching networks inside the desktop wallet updates Nektar immediately.
func (a *App) refreshDesktopBrc100Session(ctx context.Context, force bool) {
	ch := a.mem.Chain()
	sess := a.loadBrc100Session()
	if sess.Disconnected || (!sess.DesktopProbed && ch.WalletMode() != "client") {
		return
	}
	endpoint := firstNonEmpty(sess.Endpoint, nwallet.DefaultDesktopWireURL)
	if !isLoopbackEndpointURL(endpoint) {
		return
	}

	a.brcProbeMu.Lock()
	if !force && time.Since(a.brcProbeAt) < brc100DesktopProbeTTL {
		a.brcProbeMu.Unlock()
		return
	}
	a.brcProbeAt = time.Now()
	a.brcProbeMu.Unlock()

	probe := nwallet.ProbeDesktopWallet(ctx, endpoint)
	if probe.Available {
		nextNet := normalizeBrcNet(probe.Network)
		nextPub := firstNonEmpty(probe.IdentityPub, sess.IdentityPubKey, ch.IdentityPubHex())
		if !sess.DesktopProbed || sess.WalletNetwork != nextNet || sess.IdentityPubKey != nextPub {
			sess.DesktopProbed = true
			sess.WalletNetwork = nextNet
			sess.IdentityPubKey = nextPub
			sess.LastConnectedAt = time.Now().UnixMilli()
			_ = a.saveBrc100Session(sess)
		}
		return
	}
	if ch.WalletMode() != "client" && sess.DesktopProbed {
		// Desktop wallet was closed while running embedded mode; fall back cleanly to local BRC-100 SQLite wallet.
		sess.DesktopProbed = false
		sess.Provider = "Embedded BRC-100"
		sess.WalletNetwork = normalizeBrcNet(ch.Network())
		sess.IdentityPubKey = ch.IdentityPubHex()
		_ = a.saveBrc100Session(sess)
	}
}

func (a *App) buildBrc100WalletState(balSpendable, balConfirmed uint64) Brc100WalletState {
	ch := a.mem.Chain()
	nodeNet := normalizeBrcNet(ch.Network())
	mode := ch.WalletMode()
	sess := a.loadBrc100Session()

	endpoint := firstNonEmpty(sess.Endpoint, nwallet.DefaultDesktopWireURL)
	custodyMode := "embedded"
	defaultProv := "Embedded BRC-100"
	if mode == "client" {
		custodyMode = "brc100-readonly"
		defaultProv = "BSV Desktop"
	}
	if sess.Disconnected {
		return Brc100WalletState{
			CustodyMode:    custodyMode,
			Connected:      false,
			Provider:       nil,
			Endpoint:       endpoint,
			IdentityPubKey: nil,
			WalletNetwork:  nil,
			NetworkMatched: false,
			ReadOnlySats:   0,
			ConfirmedSats:  0,
		}
	}

	prov := firstNonEmpty(sess.Provider, defaultProv)
	pub := firstNonEmpty(sess.IdentityPubKey, ch.IdentityPubHex())
	wNet := nodeNet
	if sess.DesktopProbed && sess.WalletNetwork != "" {
		wNet = normalizeBrcNet(sess.WalletNetwork)
	}
	matched := wNet == nodeNet
	var lastConn *int64
	if sess.LastConnectedAt > 0 {
		v := sess.LastConnectedAt
		lastConn = &v
	}
	return Brc100WalletState{
		CustodyMode:     custodyMode,
		Connected:       true,
		Provider:        &prov,
		Endpoint:        endpoint,
		IdentityPubKey:  &pub,
		WalletNetwork:   &wNet,
		NetworkMatched:  matched,
		ReadOnlySats:    balSpendable,
		ConfirmedSats:   balConfirmed,
		LastConnectedAt: lastConn,
	}
}

// checkBrc100SigningAllowed enforces active BRC-100 wallet connection and network match
// before executing spending actions such as HTTP 402 micro-probes or capsule purchases.
func (a *App) checkBrc100SigningAllowed(ctx context.Context) (ok bool, code, reason string) {
	if a.mem == nil || a.mem.Chain() == nil {
		return false, "BRC100_DISCONNECTED", "wallet chain unavailable"
	}
	a.refreshDesktopBrc100Session(ctx, false)
	st := a.buildBrc100WalletState(0, 0)
	if !st.Connected {
		return false, "BRC100_DISCONNECTED", "BRC-100 Wallet required to sign — connect to approve transactions."
	}
	if !st.NetworkMatched {
		return false, "BRC100_NETWORK_MISMATCH", "BRC-100 network mismatch — switch wallet network to sign."
	}
	return true, "", ""
}

func (a *App) handleWalletBrc100Connect(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil && err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	endpoint := strings.TrimSpace(in.Endpoint)
	if endpoint == "" {
		endpoint = nwallet.DefaultDesktopWireURL
	}
	if !isLoopbackEndpointURL(endpoint) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "BRC-100 endpoint must be loopback (127.0.0.1 / localhost)"})
		return
	}
	provider := "BSV Desktop"
	if strings.EqualFold(strings.TrimSpace(in.Provider), "Metanet Desktop") {
		provider = "Metanet Desktop"
	}

	ch := a.mem.Chain()
	var probe nwallet.DesktopProbeStatus
	if ch.Network() != "memory" && ch.Network() != "regtest" {
		probe = nwallet.ProbeDesktopWallet(r.Context(), endpoint)
	}
	nowMs := time.Now().UnixMilli()
	var sess brc100SessionRecord

	switch {
	case probe.Available:
		probeNet := normalizeBrcNet(probe.Network)
		nodeNet := normalizeBrcNet(ch.Network())
		resolvedEndpoint := firstNonEmpty(probe.WireURL, endpoint)
		attachedPub := firstNonEmpty(probe.IdentityPub, ch.IdentityPubHex())
		// Switch live signing to the external BRC-100 Desktop wallet whenever networks match on testnet/main!
		if probeNet == nodeNet && ch.Network() != "memory" && ch.Network() != "regtest" {
			pub, aErr := ch.AttachClientSigner(r.Context(), resolvedEndpoint)
			if aErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": aErr.Error()})
				return
			}
			if pub != "" {
				attachedPub = pub
			}
		}
		sess = brc100SessionRecord{
			Provider:        provider,
			Endpoint:        resolvedEndpoint,
			DesktopProbed:   true,
			WalletNetwork:   probeNet,
			IdentityPubKey:  attachedPub,
			Disconnected:    false,
			LastConnectedAt: nowMs,
		}
	case ch.WalletMode() == "client":
		msg := firstNonEmpty(probe.Error, fmt.Sprintf("%s not reachable at %s", provider, endpoint))
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	default:
		// Embedded pure-LightBSV BRC-100 SQLite wallet is active locally even when desktop app is closed.
		sess = brc100SessionRecord{
			Provider:        "Embedded BRC-100",
			Endpoint:        endpoint,
			DesktopProbed:   false,
			WalletNetwork:   normalizeBrcNet(ch.Network()),
			IdentityPubKey:  ch.IdentityPubHex(),
			Disconnected:    false,
			LastConnectedAt: nowMs,
		}
	}

	if err := a.saveBrc100Session(sess); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	bal, _ := ch.Balance(r.Context())
	brc := a.buildBrc100WalletState(bal.SpendableSats, bal.ConfirmedSats)
	a.BroadcastDashboardEvent("wallet_updated")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "brc100": brc, "desktopAvailable": probe.Available})
}

func (a *App) handleWalletBrc100Disconnect(w http.ResponseWriter, _ *http.Request) {
	if a.mem != nil && a.mem.Chain() != nil {
		a.mem.Chain().DetachClientSigner()
	}
	sess := a.loadBrc100Session()
	sess.Disconnected = true
	if err := a.saveBrc100Session(sess); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	brc := a.buildBrc100WalletState(0, 0)
	a.BroadcastDashboardEvent("wallet_updated")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "brc100": brc})
}

func (a *App) loadZKPolicyRecord() zkPolicyRecord {
	var rec zkPolicyRecord
	if a.mem == nil || a.mem.DB() == nil {
		return rec
	}
	_, _ = a.mem.DB().GetJSON(zkPolicyKVKey, &rec)
	return rec
}

func (a *App) loadZKPolicyStrict(isMain bool) bool {
	if isMain {
		return true
	}
	rec := a.loadZKPolicyRecord()
	if rec.RequireAuditedProductionZK != nil {
		return *rec.RequireAuditedProductionZK
	}
	return false
}

func (a *App) applyZKEnabled(enabled bool) {
	if a.mem != nil && a.mem.ZKEngine() != nil {
		a.mem.ZKEngine().SetEnabled(enabled)
	}
	if a.mkt != nil && a.mkt.ZKEngine() != nil {
		a.mkt.ZKEngine().SetEnabled(enabled)
	}
}

// syncInitialZKEnabled enforces disabled-by-default experimental ZK on boot unless explicitly opted in
// via Config.EnableZK (--enable-zk / NEKTAR_ENABLE_ZK=1) or a persisted operator policy toggle.
func (a *App) syncInitialZKEnabled() {
	enabled := a.cfg.EnableZK
	if !enabled {
		if rec := a.loadZKPolicyRecord(); rec.ExperimentalZKEnabled != nil {
			enabled = *rec.ExperimentalZKEnabled
		}
	}
	a.applyZKEnabled(enabled)
}

func (a *App) buildDashboardZKReadiness() DashboardZKReadiness {
	st := a.mem.ZKEngine().Status()
	net := firstNonEmpty(st.Network, a.mem.Chain().Network())
	isMain := normalizeBrcNet(net) == "main"
	strict := a.loadZKPolicyStrict(isMain)
	enabled := st.Enabled

	srsMode := "dev"
	if !st.SRSSynthetic && st.SRSProvenance != "" {
		srsMode = "universal-production"
	}
	srsSha := st.SRSProvenance
	if srsSha == "" {
		srsSha = "lazy-compile-on-first-proof"
	}
	circuits := []string{
		zk.CircuitBlindSaleCompact,
		zk.CircuitBlindSaleVolumetric,
		zk.CircuitMembershipClearance,
		zk.CircuitPrivateDerivation,
	}
	vkMode := "dev"
	contributors := 0
	if st.Groth16Production {
		vkMode = "ceremony-production"
		contributors = 3
	}

	return DashboardZKReadiness{
		Network:                    net,
		Experimental:               true,
		Enabled:                    enabled,
		SRSProvenance:              st.SRSProvenance,
		SRSSynthetic:               st.SRSSynthetic,
		Groth16Production:          st.Groth16Production,
		CompiledCircuits:           st.CompiledCircuits,
		CacheDir:                   st.CacheDir,
		ExternalAuditCompleted:     false,
		RequireAuditedProductionZK: strict,
		Gear1Plonk: Gear1PlonkStatus{
			Experimental:   true,
			Enabled:        enabled,
			Scheme:         "BN254 PLONK",
			SRSMode:        srsMode,
			SRSSha256:      srsSha,
			Circuits:       circuits,
			MainnetAllowed: false,
			AuditStatus:    "unaudited",
		},
		Gear2Groth16: Gear2Groth16Status{
			Experimental:         true,
			Enabled:              enabled,
			Scheme:               "BN254 Groth16 (5-input)",
			VKMode:               vkMode,
			CeremonyContributors: contributors,
			RequiredContributors: 3,
			CovenantName:         "NektarGrothClaim",
			MainnetAllowed:       false,
			AuditStatus:          "unaudited",
		},
	}
}

func (a *App) handleZKPolicy(w http.ResponseWriter, r *http.Request) {
	var in zkPolicyRecord
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	cur := a.loadZKPolicyRecord()
	if in.ExperimentalZKEnabled != nil {
		v := *in.ExperimentalZKEnabled
		cur.ExperimentalZKEnabled = &v
	}
	if in.RequireAuditedProductionZK != nil {
		v := *in.RequireAuditedProductionZK
		cur.RequireAuditedProductionZK = &v
	}
	isMain := normalizeBrcNet(a.mem.Chain().Network()) == "main"
	if isMain {
		t := true
		cur.RequireAuditedProductionZK = &t
	}
	if a.mem != nil && a.mem.DB() != nil {
		if err := a.mem.DB().SetJSON(zkPolicyKVKey, cur); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	if cur.ExperimentalZKEnabled != nil {
		a.applyZKEnabled(*cur.ExperimentalZKEnabled)
	}
	zkState := a.buildDashboardZKReadiness()
	a.BroadcastDashboardEvent("policy_updated")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "zk": zkState})
}

func (a *App) evaluateReceiptZKAttestation(att *reasoning.ZKAttestation) *VerifyZKAttestation {
	if att == nil {
		return nil
	}
	readiness := a.buildDashboardZKReadiness()
	isMain := normalizeBrcNet(readiness.Network) == "main"
	isGear2 := strings.Contains(strings.ToLower(att.VerificationTier), "groth") ||
		strings.Contains(strings.ToLower(att.Scheme), "groth") ||
		att.CircuitID == zk.CircuitOnChainVerdict

	tier := "gear1_plonk"
	keysetMode := "dev"
	contributors := 0
	required := 3
	covenantName := ""
	if isGear2 {
		tier = "gear2_groth16"
		covenantName = "NektarGrothClaim"
		contributors = readiness.Gear2Groth16.CeremonyContributors
		required = readiness.Gear2Groth16.RequiredContributors
		if readiness.Gear2Groth16.VKMode == "ceremony-production" {
			keysetMode = "production-ceremony"
		}
	} else if readiness.Gear1Plonk.SRSMode == "universal-production" {
		keysetMode = "production-ceremony"
	}

	auditStatus := "unaudited"
	if readiness.ExternalAuditCompleted {
		auditStatus = "audited"
	}
	ceremonyDone := !isGear2 || contributors >= required
	mainnetEligible := keysetMode == "production-ceremony" && ceremonyDone && auditStatus == "audited"
	policyAllowed := readiness.Enabled && (mainnetEligible || (!isMain && !readiness.RequireAuditedProductionZK))

	qual, note := formatZKAttestationNotice(zkNoticeInput{
		IsGear2:         isGear2,
		Enabled:         readiness.Enabled,
		MainnetEligible: mainnetEligible,
		PolicyAllowed:   policyAllowed,
		IsMain:          isMain,
		Contributors:    contributors,
		Required:        required,
		CircuitID:       att.CircuitID,
		CovenantName:    covenantName,
	})
	return &VerifyZKAttestation{
		ZKTier:               tier,
		ZKScheme:             firstNonEmpty(att.Scheme, "BN254 PLONK"),
		ZKCircuitID:          firstNonEmpty(att.CircuitID, zk.CircuitPrivateDerivation),
		ZKProofCommit:        att.ProofCommit,
		KeysetMode:           keysetMode,
		AuditStatus:          auditStatus,
		CeremonyContributors: contributors,
		RequiredContributors: required,
		CovenantName:         covenantName,
		ZKAttested:           true,
		Experimental:         true,
		MainnetEligible:      mainnetEligible,
		PolicyAllowed:        policyAllowed,
		TrustQualifier:       qual,
		PolicyNote:           note,
	}
}

type zkNoticeInput struct {
	IsGear2         bool
	Enabled         bool
	MainnetEligible bool
	PolicyAllowed   bool
	IsMain          bool
	Contributors    int
	Required        int
	CircuitID       string
	CovenantName    string
}

func formatZKAttestationNotice(in zkNoticeInput) (string, string) {
	if !in.Enabled {
		tierName := "Gear 1 PLONK"
		if in.IsGear2 {
			tierName = "Gear 2 Groth16"
		}
		return "Experimental · Disabled",
			fmt.Sprintf("Experimental %s ZK verification is disabled by default. Opt in via --enable-zk, NEKTAR_ENABLE_ZK=1, or Settings -> Experimental ZK.", tierName)
	}
	if in.MainnetEligible {
		if in.IsGear2 {
			return fmt.Sprintf("Experimental · Ceremony VK (%d/%d) · Audited", in.Contributors, in.Required),
				fmt.Sprintf("Verified experimental 5-input BN254 Groth16 proof for %s under audited ceremony verifying key.", firstNonEmpty(in.CovenantName, "NektarGrothClaim"))
		}
		return "Experimental · Universal SRS · Audited",
			fmt.Sprintf("Verified experimental BN254 PLONK proof for %s under audited universal KZG SRS.", in.CircuitID)
	}
	if in.IsGear2 {
		qual := fmt.Sprintf("Experimental · %d/%d Ceremony · Dev VK · Unaudited", in.Contributors, in.Required)
		switch {
		case in.IsMain:
			return qual, "Blocked on Mainnet: experimental Gear 2 Groth16 uses an unaudited development verifying key (requires >= 3 Phase-2 MPC ceremony contributors and external audit)."
		case !in.PolicyAllowed:
			return qual, `Blocked by operator ZK policy: unaudited experimental Gear 2 Dev VK proofs are rejected while "Block unaudited dev ZK proofs" is enabled.`
		default:
			return qual, "Experimental testnet-only Dev VK (unaudited): cryptographically verified against local development parameters; permanently blocked on Mainnet until >= 3 ceremony contributors and external audit."
		}
	}
	qual := "Experimental · Dev SRS · Unaudited (testnet only)"
	switch {
	case in.IsMain:
		return qual, "Blocked on Mainnet: experimental Gear 1 PLONK uses an unaudited development KZG SRS (ErrMainnetDevSRSDisallowed)."
	case !in.PolicyAllowed:
		return qual, `Blocked by operator ZK policy: unaudited experimental Gear 1 Dev SRS proofs are rejected while "Block unaudited dev ZK proofs" is enabled.`
	default:
		return qual, "Experimental testnet-only Dev SRS (unaudited): cryptographically verified against local development KZG parameters; blocked on Mainnet until external audit."
	}
}

// writeVerifyReceiptJSONWithAsOf enriches ReceiptVerification with evaluated trust report, asOfBlock, and ZK policy metadata.
func (a *App) writeVerifyReceiptJSONWithAsOf(w http.ResponseWriter, ver *memory.ReceiptVerification, asOfBlock int64) {
	if ver == nil {
		writeJSON(w, http.StatusOK, ver)
		return
	}
	raw, err := json.Marshal(ver)
	if err != nil {
		writeJSON(w, http.StatusOK, ver)
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeJSON(w, http.StatusOK, ver)
		return
	}
	if tr := a.buildReceiptTrustReport(ver, asOfBlock); tr != nil {
		payload["trustReport"] = tr
	}
	if ver.Receipt != nil && ver.Receipt.ZKAttestation != nil {
		zkAtt := a.evaluateReceiptZKAttestation(ver.Receipt.ZKAttestation)
		payload["zkAttestation"] = zkAtt
		if zkAtt != nil && !zkAtt.PolicyAllowed {
			payload["ok"] = false
			payload["verdict"] = "red"
			payload["reason"] = zkAtt.PolicyNote
		}
	}
	writeJSON(w, http.StatusOK, payload)
}
