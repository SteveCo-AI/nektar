package reputation

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

// Attestation is a canonical RFC 8949 CBOR reputation attestation (`nektarrep2.*`),
// cryptographically bound to verified on-chain BSV settlement (`nektardr2.*`, `nektarx1.*`, or `nektarfault1.*`).
type Attestation struct {
	Version          uint64   `json:"v"`
	Net              string   `json:"net"`
	Seq              uint32   `json:"seq"`
	EvidenceKind     uint8    `json:"evidenceKind"` // 1=bilateral_deal, 2=bilateral_box, 3=unilateral_fault
	Role             string   `json:"role"`         // buyer_rates_seller | buyer_rates_box_seller | buyer_unilateral_fault | seller_rates_buyer
	IssuerPub        string   `json:"issuerPub"`
	SubjectPub       string   `json:"subjectPub"`
	OntologyID       string   `json:"ontologyId"`
	DealID           string   `json:"dealId"`
	DealReceiptHash  string   `json:"dealReceiptHash"`
	DealReceiptToken string   `json:"dealReceiptToken,omitempty"` // nektardr2.*, nektarx1.*, or nektarfault1.*
	SettledSats      uint64   `json:"settledSats"`
	Scores           Vector6D `json:"scores"`
	EvidenceHash     string   `json:"evidenceHash,omitempty"`
	BlogsSeq         uint64   `json:"blogsSeq,omitempty"`
	AdvisoryNote     string   `json:"advisoryNote"`
	Timestamp        int64    `json:"ts"`
	SigHex           string   `json:"sig,omitempty"`
	AttestHash       string   `json:"attestHash,omitempty"`
}

// VerifyOpts configures strict network, clock-skew, and evidence-verifier checks for VerifyAttestationAt.
type VerifyOpts struct {
	ExpectedNet  string
	NowUnix      int64
	VerifyDeal   DealReceiptVerifier
	VerifyBox    DealReceiptVerifier
	VerifyFault  DealReceiptVerifier
	KnownBinding *DealReceiptBinding
}

func defaultEvidenceKindForRole(role string) uint8 {
	switch role {
	case RoleBuyerRatesBoxSeller:
		return EvidenceBilateralBox
	case RoleBuyerUnilateralFault:
		return EvidenceUnilateralFault
	default:
		return EvidenceBilateralDeal
	}
}

func validateAttestationBody(a *Attestation) error {
	if a == nil {
		return errors.New("reputation: nil attestation")
	}
	if err := validateAttestationRoleAndEvidence(a); err != nil {
		return err
	}
	if err := validateAttestationPartiesAndRefs(a); err != nil {
		return err
	}
	return validateAttestationScoresAndMeta(a)
}

func validateAttestationRoleAndEvidence(a *Attestation) error {
	if a.Version == 0 {
		a.Version = AttestationVersion
	}
	if a.Version != AttestationVersion {
		return fmt.Errorf("reputation: unsupported attestation version %d (want %d)", a.Version, AttestationVersion)
	}
	a.Net = core.NormalizeNetworkDefault(a.Net)
	if a.Seq == 0 {
		a.Seq = 1
	}
	if !IsValidRole(a.Role) {
		return fmt.Errorf("reputation: invalid role %q", a.Role)
	}
	if a.EvidenceKind == 0 {
		a.EvidenceKind = defaultEvidenceKindForRole(a.Role)
	}
	switch a.EvidenceKind {
	case EvidenceBilateralDeal:
		if a.Role != RoleBuyerRatesSeller && a.Role != RoleSellerRatesBuyer {
			return fmt.Errorf("reputation: role %q incompatible with bilateral deal evidence", a.Role)
		}
	case EvidenceBilateralBox:
		if a.Role != RoleBuyerRatesBoxSeller {
			return fmt.Errorf("reputation: role %q incompatible with WASM box evidence", a.Role)
		}
	case EvidenceUnilateralFault:
		if a.Role != RoleBuyerUnilateralFault {
			return fmt.Errorf("reputation: role %q incompatible with unilateral fault evidence", a.Role)
		}
	default:
		return fmt.Errorf("reputation: invalid evidenceKind %d", a.EvidenceKind)
	}
	return nil
}

func validateAttestationPartiesAndRefs(a *Attestation) error {
	a.IssuerPub = strings.ToLower(strings.TrimSpace(a.IssuerPub))
	a.SubjectPub = strings.ToLower(strings.TrimSpace(a.SubjectPub))
	if _, _, err := core.ParseStrictCompressedPubKey(a.IssuerPub); err != nil {
		return fmt.Errorf("reputation: invalid issuerPub: %w", err)
	}
	if _, _, err := core.ParseStrictCompressedPubKey(a.SubjectPub); err != nil {
		return fmt.Errorf("reputation: invalid subjectPub: %w", err)
	}
	if strings.EqualFold(a.IssuerPub, a.SubjectPub) {
		return errors.New("reputation: self-rating is forbidden (issuerPub == subjectPub)")
	}
	a.OntologyID = NormalizeOntologyID(a.OntologyID)
	a.DealID = strings.TrimSpace(a.DealID)
	a.DealReceiptHash = strings.ToLower(strings.TrimSpace(a.DealReceiptHash))
	if a.DealID == "" {
		return errors.New("reputation: dealId is required")
	}
	if len(a.DealReceiptHash) != 64 {
		return errors.New("reputation: dealReceiptHash must be 64-char hex")
	}
	if _, err := hex.DecodeString(a.DealReceiptHash); err != nil {
		return fmt.Errorf("reputation: invalid dealReceiptHash hex: %w", err)
	}
	if a.SettledSats == 0 {
		return errors.New("reputation: zero-satoshi settlement cannot mint reputation (settledSats > 0 required)")
	}
	return nil
}

func validateAttestationScoresAndMeta(a *Attestation) error {
	for name, val := range map[string]int64{
		"accBp":    a.Scores.AccBP,
		"consBp":   a.Scores.ConsBP,
		"dispBp":   a.Scores.DispBP,
		"predBp":   a.Scores.PredBP,
		"collabBp": a.Scores.CollabBP,
		"provBp":   a.Scores.ProvBP,
	} {
		if val < 0 || val > MaxBP {
			return fmt.Errorf("reputation: score %s=%d out of [0, %d]", name, val, MaxBP)
		}
	}
	a.Scores.CompositeBP = ComputeComposite6D(
		a.Scores.AccBP, a.Scores.ConsBP, a.Scores.DispBP,
		a.Scores.PredBP, a.Scores.CollabBP, a.Scores.ProvBP,
	)
	if a.EvidenceKind == EvidenceUnilateralFault && (a.Scores.CompositeBP > 3000 || a.Scores.DispBP > 2500) {
		return errors.New("reputation: unilateral fault attestation cannot carry positive trust scores")
	}
	a.Scores.SubjectPub = a.SubjectPub
	a.Scores.OntologyID = a.OntologyID
	a.Scores.SubjectRole = SubjectRoleFor(a.Role)
	if strings.TrimSpace(a.AdvisoryNote) == "" {
		a.AdvisoryNote = AdvisoryReputationNote
	}
	if a.Timestamp <= 0 {
		return errors.New("reputation: timestamp must be > 0")
	}
	a.EvidenceHash = strings.ToLower(strings.TrimSpace(a.EvidenceHash))
	if a.EvidenceHash == "" {
		return nil
	}
	if len(a.EvidenceHash) != 64 {
		return errors.New("reputation: evidenceHash must be 64-char hex when set")
	}
	if _, err := hex.DecodeString(a.EvidenceHash); err != nil {
		return fmt.Errorf("reputation: invalid evidenceHash hex: %w", err)
	}
	return nil
}

func attestationBodyPairs(a Attestation) cbor.Map {
	m := cbor.Map{
		{Key: uint64(1), Val: a.Version},
		{Key: uint64(2), Val: a.Role},
		{Key: uint64(3), Val: a.IssuerPub},
		{Key: uint64(4), Val: a.SubjectPub},
		{Key: uint64(5), Val: NormalizeOntologyID(a.OntologyID)},
		{Key: uint64(6), Val: a.DealID},
		{Key: uint64(7), Val: a.DealReceiptHash},
		{Key: uint64(8), Val: uint64(a.Scores.AccBP)},
		{Key: uint64(9), Val: uint64(a.Scores.ConsBP)},
		{Key: uint64(10), Val: uint64(a.Scores.DispBP)},
		{Key: uint64(11), Val: uint64(a.Scores.PredBP)},
		{Key: uint64(12), Val: uint64(a.Scores.CollabBP)},
		{Key: uint64(13), Val: uint64(a.Scores.ProvBP)},
		{Key: uint64(14), Val: a.EvidenceHash},
		{Key: uint64(15), Val: a.AdvisoryNote},
		{Key: uint64(16), Val: uint64(a.Timestamp)},
		{Key: uint64(19), Val: a.Net},
		{Key: uint64(20), Val: uint64(a.Seq)},
		{Key: uint64(21), Val: uint64(a.EvidenceKind)},
		{Key: uint64(22), Val: a.SettledSats},
	}
	if a.BlogsSeq > 0 {
		m = append(m, cbor.Pair{Key: uint64(23), Val: a.BlogsSeq})
	}
	return m
}

// AttestationDigest returns DSHA256(TagRepAttestV2 || CanonicalCBOR(body)).
func AttestationDigest(a Attestation) ([]byte, error) {
	if err := validateAttestationBody(&a); err != nil {
		return nil, err
	}
	return core.HashCBOR(core.TagRepAttestV2, attestationBodyPairs(a))
}

// SignAttestation canonicalizes a, computes its v2 CBOR digest, and signs it via the wallet digest signer.
func SignAttestation(a *Attestation, issuerPubHex string, signDigest func(digest []byte) ([]byte, error)) error {
	if a == nil || signDigest == nil {
		return errors.New("reputation: attestation and signer are required")
	}
	if a.Version == 0 {
		a.Version = AttestationVersion
	}
	if issuerPubHex != "" {
		a.IssuerPub = issuerPubHex
	}
	if strings.TrimSpace(a.AdvisoryNote) == "" {
		a.AdvisoryNote = AdvisoryReputationNote
	}
	if err := validateAttestationBody(a); err != nil {
		return err
	}
	digest, err := AttestationDigest(*a)
	if err != nil {
		return err
	}
	sig, err := signDigest(digest)
	if err != nil {
		return fmt.Errorf("reputation: sign attestation: %w", err)
	}
	a.SigHex = hex.EncodeToString(sig)
	a.AttestHash = hex.EncodeToString(digest)
	return nil
}

// EncodeAttestationToken serializes a signed Attestation into a compact `nektarrep2.<base64url>` canonical CBOR token.
func EncodeAttestationToken(a Attestation) (string, error) {
	if err := validateAttestationBody(&a); err != nil {
		return "", err
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(a.SigHex))
	if err != nil || len(sigBytes) == 0 {
		return "", errors.New("reputation: signed attestation requires valid sig hex")
	}
	m := attestationBodyPairs(a)
	m = append(m, cbor.Pair{Key: uint64(17), Val: sigBytes})
	if tok := strings.TrimSpace(a.DealReceiptToken); tok != "" {
		m = append(m, cbor.Pair{Key: uint64(18), Val: tok})
	}
	raw, err := core.EncodeCBOR(m)
	if err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// MaxAttestationTokenBytes caps incoming nektarrep2.* token length before base64/CBOR decoding (includes embedded SPV BEEF).
const MaxAttestationTokenBytes = 64 << 10

var attestationTokenKnownKeys = core.KnownKeyRange(1, 24)

type cborMapReader struct {
	m   map[uint64]cbor.Value
	err error
}

func (r *cborMapReader) str(k uint64) string {
	if r.err != nil {
		return ""
	}
	v, ok := r.m[k]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		r.err = fmt.Errorf("reputation: key %d expected text", k)
		return ""
	}
	return s
}

func (r *cborMapReader) u64(k uint64) uint64 {
	if r.err != nil {
		return 0
	}
	v, ok := r.m[k]
	if !ok {
		return 0
	}
	u, ok := v.(uint64)
	if !ok {
		r.err = fmt.Errorf("reputation: key %d expected uint64", k)
		return 0
	}
	return u
}

// DecodeAttestationToken strictly decodes a `nektarrep2.<base64url>` canonical CBOR token.
func DecodeAttestationToken(token string) (*Attestation, error) {
	tok := strings.TrimSpace(token)
	if len(tok) > MaxAttestationTokenBytes {
		return nil, fmt.Errorf("reputation: token exceeds max %d bytes", MaxAttestationTokenBytes)
	}
	if !strings.HasPrefix(tok, TokenPrefix) {
		return nil, fmt.Errorf("reputation: token missing %q prefix", TokenPrefix)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, TokenPrefix))
	if err != nil {
		return nil, fmt.Errorf("reputation: decode token base64: %w", err)
	}
	val, err := core.DecodeCBOR(raw)
	if err != nil {
		return nil, fmt.Errorf("reputation: decode canonical cbor: %w", err)
	}
	um, _, err := core.SplitCBORMap(val, attestationTokenKnownKeys)
	if err != nil {
		return nil, fmt.Errorf("reputation: attestation map: %w", err)
	}

	rd := &cborMapReader{m: um}
	ver := rd.u64(1)
	role := rd.str(2)
	issuer := rd.str(3)
	subject := rd.str(4)
	ontID := rd.str(5)
	dealID := rd.str(6)
	drHash := rd.str(7)
	acc := rd.u64(8)
	cons := rd.u64(9)
	disp := rd.u64(10)
	pred := rd.u64(11)
	collab := rd.u64(12)
	prov := rd.u64(13)
	evHash := rd.str(14)
	note := rd.str(15)
	ts := rd.u64(16)
	drTok := rd.str(18)
	netName := rd.str(19)
	seq := rd.u64(20)
	evKind := rd.u64(21)
	settledSats := rd.u64(22)
	blogsSeq := rd.u64(23)
	if rd.err != nil {
		return nil, rd.err
	}
	if strings.TrimSpace(netName) == "" {
		return nil, errors.New("reputation: attestation missing net field")
	}
	sigVal, ok := um[17]
	if !ok {
		return nil, errors.New("reputation: missing signature field")
	}
	sigBytes, ok := sigVal.([]byte)
	if !ok || len(sigBytes) == 0 {
		return nil, errors.New("reputation: key 17 expected non-empty signature bytes")
	}

	a := &Attestation{
		Version:          ver,
		Net:              netName,
		Seq:              uint32(seq),
		EvidenceKind:     uint8(evKind),
		Role:             role,
		IssuerPub:        issuer,
		SubjectPub:       subject,
		OntologyID:       ontID,
		DealID:           dealID,
		DealReceiptHash:  drHash,
		DealReceiptToken: drTok,
		SettledSats:      settledSats,
		Scores: Vector6D{
			SubjectPub:  subject,
			OntologyID:  ontID,
			SubjectRole: SubjectRoleFor(role),
			AccBP:       int64(acc),
			ConsBP:      int64(cons),
			DispBP:      int64(disp),
			PredBP:      int64(pred),
			CollabBP:    int64(collab),
			ProvBP:      int64(prov),
			UpdatedAt:   int64(ts),
		},
		EvidenceHash: evHash,
		BlogsSeq:     blogsSeq,
		AdvisoryNote: note,
		Timestamp:    int64(ts),
		SigHex:       hex.EncodeToString(sigBytes),
	}
	if err := validateAttestationBody(a); err != nil {
		return nil, err
	}
	digest, err := AttestationDigest(*a)
	if err != nil {
		return nil, err
	}
	a.AttestHash = hex.EncodeToString(digest)
	return a, nil
}

// VerifyAttestation verifies a against wall-clock time and the supplied evidence verifier / binding.
func VerifyAttestation(a *Attestation, verifyDeal DealReceiptVerifier, knownBinding *DealReceiptBinding) (*DealReceiptBinding, error) {
	return VerifyAttestationAt(a, VerifyOpts{
		NowUnix:      time.Now().Unix(),
		VerifyDeal:   verifyDeal,
		VerifyBox:    verifyDeal,
		VerifyFault:  verifyDeal,
		KnownBinding: knownBinding,
	})
}

// VerifyAttestationEnvelope verifies an attestation's structural invariants, non-zero settled volume,
// unilateral fault score bounds, clock skew, network isolation, and low-S DER issuer signature
// (used by both Hub admission and full SPV-backed VerifyAttestationAt).
func VerifyAttestationEnvelope(a *Attestation, expectedNet string, nowUnix int64) error {
	if err := validateAttestationBody(a); err != nil {
		return err
	}
	if a.SettledSats == 0 {
		return errors.New("reputation: attestation requires settledSats > 0")
	}
	if a.Role == RoleBuyerUnilateralFault && (a.Scores.DispBP > 2500 || a.Scores.CompositeBP > 3000) {
		return errors.New("reputation: unilateral fault attestation scores exceed fault ceiling (disp<=2500, composite<=3000)")
	}
	if strings.TrimSpace(a.AdvisoryNote) == "" {
		return errors.New("reputation: missing honesty advisory note")
	}
	if expectedNet != "" && !netsMatchForRep(expectedNet, a.Net) {
		return fmt.Errorf("%w: attestation net %q != expected %q", core.ErrCrossNetworkArtifact, a.Net, expectedNet)
	}
	if nowUnix > 0 && a.Timestamp > nowUnix+MaxClockSkewSec {
		return fmt.Errorf("reputation: future attestation timestamp %d exceeds now %d + skew %ds", a.Timestamp, nowUnix, MaxClockSkewSec)
	}

	pub, _, err := core.ParseStrictCompressedPubKey(a.IssuerPub)
	if err != nil {
		return fmt.Errorf("reputation: invalid issuerPub: %w", err)
	}
	sig, err := core.ParseStrictLowSDER(a.SigHex)
	if err != nil {
		return fmt.Errorf("reputation: invalid low-S DER signature: %w", err)
	}
	digest, err := AttestationDigest(*a)
	if err != nil {
		return err
	}
	if !sig.Verify(digest, pub) {
		return errors.New("reputation: attestation signature verification failed")
	}
	a.AttestHash = hex.EncodeToString(digest)
	return nil
}

// VerifyAttestationAt cryptographically verifies an attestation's signature, strict clock-skew bounds,
// cross-network isolation, and on-chain settlement binding (`nektardr2.*`, `nektarx1.*`, or `nektarfault1.*`).
func VerifyAttestationAt(a *Attestation, opts VerifyOpts) (*DealReceiptBinding, error) {
	if err := VerifyAttestationEnvelope(a, opts.ExpectedNet, opts.NowUnix); err != nil {
		return nil, err
	}

	binding, err := resolveEvidenceBinding(a, opts)
	if err != nil {
		return nil, err
	}
	if binding.Net != "" && !netsMatchForRep(a.Net, binding.Net) {
		return nil, fmt.Errorf("%w: attestation net %q != receipt net %q", core.ErrCrossNetworkArtifact, a.Net, binding.Net)
	}
	if binding.PriceSats == 0 {
		return nil, errors.New("reputation: zero-satoshi receipt cannot anchor reputation")
	}
	if a.SettledSats > binding.PriceSats {
		return nil, fmt.Errorf("reputation: claimed settledSats %d exceeds verified receipt priceSats %d", a.SettledSats, binding.PriceSats)
	}
	if binding.SettledAt > 0 && a.Timestamp < binding.SettledAt-MaxClockSkewSec {
		return nil, fmt.Errorf("reputation: attestation timestamp %d predates settlement %d", a.Timestamp, binding.SettledAt)
	}
	if binding.DealID == "" || !strings.EqualFold(binding.DealID, a.DealID) {
		return nil, fmt.Errorf("reputation: dealId mismatch (%q != %q)", a.DealID, binding.DealID)
	}
	if binding.ReceiptHash == "" || !strings.EqualFold(binding.ReceiptHash, a.DealReceiptHash) {
		return nil, fmt.Errorf("reputation: dealReceiptHash mismatch (%s != %s)", a.DealReceiptHash, binding.ReceiptHash)
	}

	switch a.Role {
	case RoleBuyerRatesSeller, RoleBuyerRatesBoxSeller, RoleBuyerUnilateralFault:
		if !strings.EqualFold(a.IssuerPub, binding.BuyerPub) || !strings.EqualFold(a.SubjectPub, binding.SellerPub) {
			return nil, fmt.Errorf("reputation: %s issuer/subject do not match verified evidence", a.Role)
		}
	case RoleSellerRatesBuyer:
		if !strings.EqualFold(a.IssuerPub, binding.SellerPub) || !strings.EqualFold(a.SubjectPub, binding.BuyerPub) {
			return nil, errors.New("reputation: seller_rates_buyer issuer/subject do not match bilateral deal receipt")
		}
	default:
		return nil, fmt.Errorf("reputation: unsupported role %q", a.Role)
	}
	if bOnt := NormalizeOntologyID(binding.OntologyID); bOnt != GlobalOntologyID && a.OntologyID != GlobalOntologyID && bOnt != a.OntologyID {
		return nil, fmt.Errorf("reputation: ontologyId mismatch (%s != %s)", a.OntologyID, bOnt)
	}
	return binding, nil
}

func resolveEvidenceBinding(a *Attestation, opts VerifyOpts) (*DealReceiptBinding, error) {
	if opts.KnownBinding != nil {
		cp := *opts.KnownBinding
		return &cp, nil
	}
	tok := strings.TrimSpace(a.DealReceiptToken)
	if tok == "" {
		return nil, errors.New("reputation: attestation rejected — missing embedded settlement evidence token")
	}
	var fn DealReceiptVerifier
	switch a.EvidenceKind {
	case EvidenceBilateralBox:
		fn = opts.VerifyBox
		if fn == nil {
			fn = opts.VerifyDeal
		}
	case EvidenceUnilateralFault:
		fn = opts.VerifyFault
		if fn == nil {
			fn = opts.VerifyDeal
		}
	default:
		fn = opts.VerifyDeal
	}
	if fn == nil {
		return nil, errors.New("reputation: attestation rejected — no settlement verifier configured")
	}
	b, err := fn(tok)
	if err != nil {
		return nil, fmt.Errorf("reputation: settlement evidence verification failed: %w", err)
	}
	return b, nil
}

func netsMatchForRep(expected, actual string) bool {
	ne := core.NormalizeNetwork(expected)
	na := core.NormalizeNetwork(actual)
	if ne == "" || na == "" {
		return false
	}
	if ne == "main" || na == "main" {
		return ne == "main" && na == "main"
	}
	if ne == "testnet" || na == "testnet" {
		return ne == "testnet" && na == "testnet"
	}
	// Local test chains ("memory" and "regtest") are compatible strictly with each other, never with testnet or main.
	return (ne == "memory" || ne == "regtest") && (na == "memory" || na == "regtest")
}
