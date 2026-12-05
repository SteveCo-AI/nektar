package market

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
)

const (
	// DealReceiptVersion is the canonical schema version for network-bound triple-entry receipts.
	DealReceiptVersion = 2

	// DealReceiptTokenPrefix is the portable offline-verifiable prefix for bilaterally signed
	// triple-entry commercial deal receipts (distinct from nektarr1.* epistemic answer receipts).
	DealReceiptTokenPrefix = "nektardr2."

	// DealReceiptAdvisoryNote preserves Nektar's Honesty Rule on commercial evidence.
	DealReceiptAdvisoryNote = "Bilaterally signed third-entry commercial receipt binding network, offer, SPV payment, BRC-369 key commitment, and delivery; proves agreed exchange terms, not factual truth of purchased text."
)

// DealReceipt is the shared, bilaterally countersigned third-entry commercial evidence
// linking buyer and seller books without requiring a shared ledger operator (triple-entry-bsv-sql).
type DealReceipt struct {
	Version            int                     `json:"v"`
	Net                string                  `json:"net"`
	DealID             string                  `json:"dealId"`
	OfferID            string                  `json:"offerId"`
	BuyerPub           string                  `json:"buyerPub"`
	SellerPub          string                  `json:"sellerPub"`
	Domains            []string                `json:"domains,omitempty"`
	PriceSats          uint64                  `json:"priceSats"`
	WantHash           string                  `json:"wantHash,omitempty"`
	OfferDigestHash    string                  `json:"offerDigestHash,omitempty"`
	BuyerPolicyHash    string                  `json:"buyerPolicyHash,omitempty"`
	MatchAuditHash     string                  `json:"matchAuditHash,omitempty"`
	CedarDecision      *policy.DecisionReceipt `json:"cedarDecision,omitempty"`
	PaymentTxID        string                  `json:"paymentTxid"`
	PaymentOutputIndex uint32                  `json:"paymentOutputIndex,omitempty"`
	PaymentBEEF        []byte                  `json:"paymentBeef,omitempty"` // SPV AtomicBEEF attachment proving on-chain settlement
	PayeePub           string                  `json:"payeePub,omitempty"`    // 33-byte derived BRC-29 output pubkey matching Outputs[vout] PKH
	PayeeSig           string                  `json:"payeeSig,omitempty"`    // low-S DER proof-of-control over DealReceiptDigest
	KeyCommitment      string                  `json:"keyCommitment"`
	FragmentLeaf       string                  `json:"fragmentLeaf,omitempty"`
	NMU                *nmu.Spec               `json:"nmu,omitempty"`
	FieldsRoot         string                  `json:"fieldsRoot"`
	SettledAt          int64                   `json:"settledAt"`
	SellerSig          string                  `json:"sellerSig,omitempty"`
	BuyerSig           string                  `json:"buyerSig,omitempty"`
	AdvisoryNote       string                  `json:"advisoryNote,omitempty"`
}

// DealReceiptVerification reports offline cryptographic validation of a triple-entry DealReceipt.
type DealReceiptVerification struct {
	OK              bool   `json:"ok"`
	Net             string `json:"net,omitempty"`
	Bilateral       bool   `json:"bilateral"`
	SellerVerified  bool   `json:"sellerVerified"`
	BuyerVerified   bool   `json:"buyerVerified"`
	PayeeVerified   bool   `json:"payeeVerified,omitempty"`
	FieldsRootValid bool   `json:"fieldsRootValid"`
	CedarVerified   bool   `json:"cedarVerified,omitempty"`
	DealID          string `json:"dealId,omitempty"`
	OfferID         string `json:"offerId,omitempty"`
	PriceSats       uint64 `json:"priceSats,omitempty"`
	PaymentTxID     string `json:"paymentTxid,omitempty"`
	Error           string `json:"error,omitempty"`
	AdvisoryNote    string `json:"advisoryNote,omitempty"`
}

func (r *DealReceipt) normalizeDefaults() {
	if r.Version < DealReceiptVersion {
		r.Version = DealReceiptVersion
	}
	if n := core.NormalizeNetwork(r.Net); n != "" {
		r.Net = n
	} else {
		// Unset network defaults to local "memory" testchain, which is strictly rejected on both
		// Testnet and Mainnet (ERR_CROSS_NETWORK_ARTIFACT) while preserving ergonomics in unit tests.
		r.Net = "memory"
	}
}

// CanonicalFields returns the deterministic named-field map committed into FieldsRoot (MPE).
func (r DealReceipt) CanonicalFields() map[string][]byte {
	r.normalizeDefaults()
	doms := append([]string(nil), r.Domains...)
	sort.Strings(doms)
	m := map[string][]byte{
		"v":                  []byte(strconv.Itoa(r.Version)),
		"net":                []byte(r.Net),
		"dealId":             []byte(r.DealID),
		"offerId":            []byte(r.OfferID),
		"buyerPub":           []byte(r.BuyerPub),
		"sellerPub":          []byte(r.SellerPub),
		"domains":            []byte(strings.Join(doms, ",")),
		"priceSats":          []byte(strconv.FormatUint(r.PriceSats, 10)),
		"wantHash":           []byte(r.WantHash),
		"offerDigestHash":    []byte(r.OfferDigestHash),
		"buyerPolicyHash":    []byte(r.BuyerPolicyHash),
		"matchAuditHash":     []byte(r.MatchAuditHash),
		"paymentTxid":        []byte(r.PaymentTxID),
		"paymentOutputIndex": []byte(strconv.FormatUint(uint64(r.PaymentOutputIndex), 10)),
		"keyCommitment":      []byte(r.KeyCommitment),
		"fragmentLeaf":       []byte(r.FragmentLeaf),
		"settledAt":          []byte(strconv.FormatInt(r.SettledAt, 10)),
	}
	if r.CedarDecision != nil {
		m["cedarPolicySetHash"] = []byte(r.CedarDecision.PolicySetHash)
		m["cedarDecision"] = []byte(r.CedarDecision.Decision)
	}
	if r.NMU != nil && !r.NMU.IsEmpty() {
		addNMUFieldsToMap(m, r.NMU)
	}
	return m
}

func addNMUFieldsToMap(m map[string][]byte, spec *nmu.Spec) {
	if spec.Version != "" {
		m["nmuVersion"] = []byte(spec.Version)
	}
	if spec.Grade != "" {
		m["nmuGrade"] = []byte(nmu.NormalizeGrade(string(spec.Grade)))
	}
	if spec.UnitCount > 0 {
		m["nmuUnitCount"] = []byte(strconv.FormatUint(uint64(spec.UnitCount), 10))
	}
	if spec.SatsPer1kUnits > 0 {
		m["nmuSatsPer1kUnits"] = []byte(strconv.FormatUint(spec.SatsPer1kUnits, 10))
	}
	if spec.FreshnessClass != "" {
		m["nmuFreshnessClass"] = []byte(nmu.NormalizeFreshness(string(spec.FreshnessClass)))
	}
	if spec.ValidUntilUnix > 0 {
		m["nmuValidUntilUnix"] = []byte(strconv.FormatInt(spec.ValidUntilUnix, 10))
	}
	if spec.SubjectVersion != "" {
		m["nmuSubjectVersion"] = []byte(spec.SubjectVersion)
	}
	if spec.UsageRights != "" {
		m["nmuUsageRights"] = []byte(nmu.EffectiveRights(spec.UsageRights))
	}
	if spec.PricingMode != "" {
		m["nmuPricingMode"] = []byte(nmu.EffectivePricingMode(spec.PricingMode))
	}
	if spec.SubscriptionSec > 0 {
		m["nmuSubscriptionSec"] = []byte(strconv.FormatInt(spec.SubscriptionSec, 10))
	}
	if spec.FeedURL != "" {
		m["nmuFeedUrl"] = []byte(spec.FeedURL)
	}
}

// ComputeFieldsMPE builds the Merkle Proof Entity over r's canonical commercial fields.
func (r DealReceipt) ComputeFieldsMPE() (*core.MPE, error) {
	r.normalizeDefaults()
	return core.BuildMPE(r.CanonicalFields())
}

// DealReceiptDigest computes the domain-separated, network-bound digest signed by both Seller and Buyer.
func DealReceiptDigest(r DealReceipt) ([]byte, error) {
	r.normalizeDefaults()
	if r.FieldsRoot == "" {
		mpe, err := r.ComputeFieldsMPE()
		if err != nil {
			return nil, err
		}
		r.FieldsRoot = mpe.RootHex
	}
	fieldsRootBytes, err := hex.DecodeString(r.FieldsRoot)
	if err != nil || len(fieldsRootBytes) != 32 {
		return nil, errors.New("deal-receipt: invalid 32-byte fieldsRoot hex")
	}
	return core.DSHA256(core.Concat(
		core.TagDealReceiptV2,
		core.U64LE(uint64(r.Version)),
		core.Field([]byte(r.Net)),
		core.Field([]byte(r.DealID)),
		core.Field([]byte(r.OfferID)),
		core.Field([]byte(r.BuyerPub)),
		core.Field([]byte(r.SellerPub)),
		core.U64LE(r.PriceSats),
		core.Field([]byte(r.PaymentTxID)),
		core.U64LE(uint64(r.PaymentOutputIndex)),
		core.Field([]byte(r.KeyCommitment)),
		core.Field([]byte(r.FragmentLeaf)),
		core.Field(fieldsRootBytes),
		core.U64LE(uint64(r.SettledAt)),
	)), nil
}

// FinalizeFieldsRoot computes and binds r.FieldsRoot and default Version/Net/AdvisoryNote.
func (r *DealReceipt) FinalizeFieldsRoot() error {
	if r == nil {
		return errors.New("deal-receipt: nil receipt")
	}
	r.normalizeDefaults()
	if r.AdvisoryNote == "" {
		r.AdvisoryNote = DealReceiptAdvisoryNote
	}
	mpe, err := r.ComputeFieldsMPE()
	if err != nil {
		return err
	}
	r.FieldsRoot = mpe.RootHex
	return nil
}

// SignDealReceiptSeller signs r using the seller's BRC-43 digest signer (preserving zero raw key exposure).
func SignDealReceiptSeller(ctx context.Context, sellerPub string, signDigest func(context.Context, []byte) ([]byte, error), r *DealReceipt) error {
	if r == nil || sellerPub == "" || signDigest == nil {
		return errors.New("deal-receipt: missing receipt, sellerPub, or signer")
	}
	if _, _, err := core.ParseStrictCompressedPubKey(sellerPub); err != nil {
		return fmt.Errorf("deal-receipt: invalid sellerPub: %w", err)
	}
	r.SellerPub = sellerPub
	if err := r.FinalizeFieldsRoot(); err != nil {
		return err
	}
	digest, err := DealReceiptDigest(*r)
	if err != nil {
		return err
	}
	sig, err := signDigest(ctx, digest)
	if err != nil {
		return err
	}
	r.SellerSig = hex.EncodeToString(sig)
	return nil
}

// SignDealReceiptBuyer countersigns r using the buyer's digest signer.
func SignDealReceiptBuyer(ctx context.Context, buyerPub string, signDigest func(context.Context, []byte) ([]byte, error), r *DealReceipt) error {
	if r == nil || buyerPub == "" || signDigest == nil {
		return errors.New("deal-receipt: missing receipt, buyerPub, or signer")
	}
	if _, _, err := core.ParseStrictCompressedPubKey(buyerPub); err != nil {
		return fmt.Errorf("deal-receipt: invalid buyerPub: %w", err)
	}
	if r.SellerSig != "" && r.BuyerPub != "" && !strings.EqualFold(r.BuyerPub, buyerPub) {
		return fmt.Errorf("deal-receipt: buyerPub %s mismatches seller-signed buyerPub %s", buyerPub, r.BuyerPub)
	}
	if r.BuyerPub == "" {
		r.BuyerPub = buyerPub
		r.FieldsRoot = ""
	}
	r.normalizeDefaults()
	if r.AdvisoryNote == "" {
		r.AdvisoryNote = DealReceiptAdvisoryNote
	}
	if r.SellerSig == "" || r.FieldsRoot == "" {
		if err := r.FinalizeFieldsRoot(); err != nil {
			return err
		}
	}
	digest, err := DealReceiptDigest(*r)
	if err != nil {
		return err
	}
	sig, err := signDigest(ctx, digest)
	if err != nil {
		return err
	}
	r.BuyerSig = hex.EncodeToString(sig)
	return nil
}

// SelectiveDisclose produces an offline-verifiable MPE proof exposing ONLY the requested fields.
func (r DealReceipt) SelectiveDisclose(fields []string) (*core.SelectiveDisclosureProof, error) {
	mpe, err := r.ComputeFieldsMPE()
	if err != nil {
		return nil, err
	}
	return mpe.ProveFields(fields)
}

// EncodeDealReceiptToken serializes r into a portable `nektardr2.<base64url>` canonical CBOR token.
func EncodeDealReceiptToken(r DealReceipt) (string, error) {
	if err := r.FinalizeFieldsRoot(); err != nil {
		return "", err
	}
	raw, err := EncodeDealReceiptCBOR(r)
	if err != nil {
		return "", err
	}
	return DealReceiptTokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeDealReceiptToken parses a bounded `nektardr2.<base64url>` canonical CBOR token back into a DealReceipt.
func DecodeDealReceiptToken(token string) (*DealReceipt, error) {
	tok := strings.TrimSpace(token)
	if len(tok) > MaxDealReceiptTokenBytes {
		return nil, fmt.Errorf("deal-receipt: token exceeds max %d bytes", MaxDealReceiptTokenBytes)
	}
	if !strings.HasPrefix(tok, DealReceiptTokenPrefix) {
		return nil, errors.New("deal-receipt: token must start with nektardr2. prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, DealReceiptTokenPrefix))
	if err != nil {
		return nil, fmt.Errorf("deal-receipt: base64 decode: %w", err)
	}
	return DecodeDealReceiptCBOR(raw)
}

// VerifyDealReceipt verifies r's MPE FieldsRoot, optional signed CedarDecision, and Seller/Buyer low-S DER signatures.
func VerifyDealReceipt(r DealReceipt, requireBilateral bool) DealReceiptVerification {
	return VerifyDealReceiptForNetwork(r, "", requireBilateral)
}

// VerifyDealReceiptForNetwork verifies r and additionally enforces that r.Net matches expectedNet when non-empty.
func VerifyDealReceiptForNetwork(r DealReceipt, expectedNet string, requireBilateral bool) DealReceiptVerification {
	r.normalizeDefaults()
	res := DealReceiptVerification{
		Net:          r.Net,
		DealID:       r.DealID,
		OfferID:      r.OfferID,
		PriceSats:    r.PriceSats,
		PaymentTxID:  r.PaymentTxID,
		AdvisoryNote: DealReceiptAdvisoryNote,
	}
	if expectedNet != "" && !dealReceiptNetsMatch(expectedNet, r.Net) {
		res.Error = fmt.Sprintf("%s: receipt net %q != expected %q", core.ErrCrossNetworkArtifact.Error(), r.Net, expectedNet)
		return res
	}
	if r.DealID == "" || r.OfferID == "" || r.PaymentTxID == "" || r.KeyCommitment == "" {
		res.Error = "missing required commercial fields (dealId, offerId, paymentTxid, keyCommitment)"
		return res
	}
	if strings.EqualFold(strings.TrimSpace(r.BuyerPub), strings.TrimSpace(r.SellerPub)) && r.BuyerPub != "" {
		res.Error = "self-dealing receipt rejected (buyerPub == sellerPub)"
		return res
	}
	mpe, err := r.ComputeFieldsMPE()
	if err != nil {
		res.Error = "compute MPE: " + err.Error()
		return res
	}
	if !strings.EqualFold(mpe.RootHex, r.FieldsRoot) {
		res.Error = fmt.Sprintf("fieldsRoot mismatch: got %s recomputed %s", r.FieldsRoot, mpe.RootHex)
		return res
	}
	res.FieldsRootValid = true

	if r.CedarDecision != nil {
		if err := policy.VerifyDecisionReceipt(*r.CedarDecision); err != nil {
			res.Error = "cedar decision receipt invalid: " + err.Error()
			return res
		}
		res.CedarVerified = true
	}

	digest, err := DealReceiptDigest(r)
	if err != nil {
		res.Error = err.Error()
		return res
	}

	if r.SellerSig != "" {
		if errMsg := verifyReceiptPartySig("seller", r.SellerPub, r.SellerSig, digest); errMsg != "" {
			res.Error = errMsg
			return res
		}
		res.SellerVerified = true
	}
	if r.BuyerSig != "" {
		if errMsg := verifyReceiptPartySig("buyer", r.BuyerPub, r.BuyerSig, digest); errMsg != "" {
			res.Error = errMsg
			return res
		}
		res.BuyerVerified = true
	}
	if r.PayeePub != "" || r.PayeeSig != "" {
		if errMsg := verifyReceiptPartySig("payee", r.PayeePub, r.PayeeSig, digest); errMsg != "" {
			res.Error = errMsg
			return res
		}
		res.PayeeVerified = true
	}

	res.Bilateral = res.SellerVerified && res.BuyerVerified
	if requireBilateral && !res.Bilateral {
		res.Error = fmt.Sprintf("bilateral countersignature required (seller=%v buyer=%v)", res.SellerVerified, res.BuyerVerified)
		return res
	}
	if !res.SellerVerified && !res.BuyerVerified {
		res.Error = "receipt has neither valid sellerSig nor valid buyerSig"
		return res
	}
	res.OK = true
	return res
}

func dealReceiptNetsMatch(expected, actual string) bool {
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
	return (ne == "memory" || ne == "regtest") && (na == "memory" || na == "regtest")
}

func verifyP2PKHOutputMatchesPayee(lockingScript []byte, payeePubHex string) bool {
	_, pubBytes, err := core.ParseStrictCompressedPubKey(payeePubHex)
	if err != nil {
		return false
	}
	pkh := core.Hash160(pubBytes)
	if len(lockingScript) == 25 &&
		lockingScript[0] == 0x76 && lockingScript[1] == 0xa9 && lockingScript[2] == 0x14 &&
		lockingScript[23] == 0x88 && lockingScript[24] == 0xac {
		return bytes.Equal(lockingScript[3:23], pkh)
	}
	return bytes.Contains(lockingScript, pkh)
}

func verifyReceiptPartySig(role, pubHex, sigHex string, digest []byte) string {
	err := core.FastVerifyStrictHex(pubHex, sigHex, digest)
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, core.ErrNonCanonicalPubKey):
		return "invalid " + role + "Pub: " + err.Error()
	case errors.Is(err, core.ErrNonCanonicalDER), errors.Is(err, core.ErrHighSSignature):
		return "invalid " + role + "Sig: " + err.Error()
	default:
		return role + "Sig verification failed"
	}
}

func sha256CanonicalHex(v any) string {
	b, err := core.CanonicalJSON(v)
	if err != nil || len(b) == 0 {
		return ""
	}
	return hex.EncodeToString(core.SHA256(b))
}
