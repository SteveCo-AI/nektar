package reputation

import "strings"

const (
	// RoleBuyerRatesSeller identifies a buyer's post-purchase evaluation of a Memory Capsule seller.
	RoleBuyerRatesSeller = "buyer_rates_seller"
	// RoleBuyerRatesBoxSeller identifies a buyer's post-execution evaluation of a pay-per-call WASM Box seller.
	RoleBuyerRatesBoxSeller = "buyer_rates_box_seller"
	// RoleBuyerUnilateralFault identifies a buyer's unilateral SPV-proven non-delivery or corrupt-delivery warning.
	RoleBuyerUnilateralFault = "buyer_unilateral_fault"
	// RoleSellerRatesBuyer identifies a seller's bilateral evaluation of a buyer's collaboration quality.
	RoleSellerRatesBuyer = "seller_rates_buyer"

	// SubjectRoleSeller scopes reputation strictly to Seller behavior (Capsules & WASM Boxes).
	SubjectRoleSeller = "seller"
	// SubjectRoleBuyer scopes reputation strictly to Buyer collaboration behavior.
	SubjectRoleBuyer = "buyer"

	// EvidenceBilateralDeal binds an attestation to a bilaterally signed nektardr2.* receipt + SPV payment proof.
	EvidenceBilateralDeal uint8 = 1
	// EvidenceBilateralBox binds an attestation to a seller-signed nektarx1.* WASM Box receipt + SPV payment proof.
	EvidenceBilateralBox uint8 = 2
	// EvidenceUnilateralFault binds a slashing warning to a seller-signed offer + SPV payment + fault proof.
	EvidenceUnilateralFault uint8 = 3

	// AttestationVersion is the canonical CBOR schema version for nektarrep2.* attestations.
	AttestationVersion uint64 = 2

	// TokenPrefix is the canonical wire prefix for signed CBOR v2 reputation attestations.
	TokenPrefix = "nektarrep2."
	// FaultTokenPrefix is the canonical wire prefix for signed unilateral fault bundles.
	FaultTokenPrefix = "nektarfault1."
	// CounterProofTokenPrefix is the canonical wire prefix for seller delivery counter-proofs.
	CounterProofTokenPrefix = "nektarcounter1."

	// MaxClockSkewSec bounds permissible clock drift on attestation timestamps against consensus/local time.
	MaxClockSkewSec int64 = 300

	// DefaultMaxSandboxDealSats is the bounded micro-deal exploration ceiling for unknown 0-sat newcomers.
	DefaultMaxSandboxDealSats uint64 = 50
	// DefaultMaxSandboxDailySats caps aggregate daily spending on unestablished sandbox sellers.
	DefaultMaxSandboxDailySats uint64 = 500

	// GlobalOntologyID is used when a deal or attestation is not pinned to a specific domain ontology.
	GlobalOntologyID = "global"

	// AdvisoryReputationNote enforces Nektar's Honesty Rule on every nektarrep2.* attestation.
	AdvisoryReputationNote = "Signed peer-observed reputation attestation bound to verified on-chain BSV settlement; proves issuer commitment and settlement linkage, never objective truth."

	// MaxBP is 100.00% in integer basis points.
	MaxBP int64 = 10000

	// DefaultHalfLifeSeconds is the 60-day exponential reputation decay half-life.
	DefaultHalfLifeSeconds int64 = 60 * 86400

	// Default deterministic trust thresholds (integer basis points & satoshis).
	DefaultMinCompositeBP   int64  = 6500
	DefaultMinAccuracyBP    int64  = 6000
	DefaultMinDisputeBP     int64  = 7000
	DefaultSlashDisputeBP   int64  = 4000
	DefaultMinEigenTrustBP  int64  = 2000
	DefaultMinBondSats      uint64 = 10000
	DefaultPriorityCollabBP int64  = 8000
)

// SubjectRoleFor maps an attestation role onto its strict target bucket ('seller' vs 'buyer').
func SubjectRoleFor(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleSellerRatesBuyer, SubjectRoleBuyer:
		return SubjectRoleBuyer
	default:
		return SubjectRoleSeller
	}
}

// IsValidRole reports whether role is a recognized v2 attestation role.
func IsValidRole(role string) bool {
	switch role {
	case RoleBuyerRatesSeller, RoleBuyerRatesBoxSeller, RoleBuyerUnilateralFault, RoleSellerRatesBuyer:
		return true
	default:
		return false
	}
}

// Vector6D holds deterministic integer-bps (0..10000) multidimensional reputation for one
// (SubjectPub, OntologyID, SubjectRole) tuple. Zero floats in consensus/policy paths.
type Vector6D struct {
	SubjectPub           string `json:"subjectPub,omitempty"`
	OntologyID           string `json:"ontologyId,omitempty"`
	SubjectRole          string `json:"subjectRole,omitempty"` // seller | buyer
	AccBP                int64  `json:"accBp"`                 // r_acc: epistemic/schema accuracy & Mangle consistency
	ConsBP               int64  `json:"consBp"`                // r_cons: temporal consistency & determinism
	DispBP               int64  `json:"dispBp"`                // r_disp: dispute-free settlement & bond integrity
	PredBP               int64  `json:"predBp"`                // r_pred: predictive / downstream task utility
	CollabBP             int64  `json:"collabBp"`              // r_collab: bilateral collaboration & latency quality
	ProvBP               int64  `json:"provBp"`                // r_prov: provenance & hardware/SPV completeness
	EigenTrustBP         int64  `json:"eigenTrustBp,omitempty"`
	CompositeBP          int64  `json:"compositeBp"`
	DirectDeals          int64  `json:"directDeals,omitempty"`
	AttestCount          int64  `json:"attestCount,omitempty"`
	UniqueCounterparties int64  `json:"uniqueCounterparties,omitempty"`
	SettledVolumeSats    uint64 `json:"settledVolumeSats,omitempty"`
	UpdatedAt            int64  `json:"updatedAt,omitempty"`
}

// ClampBP bounds any integer basis-point value to [0, 10000].
func ClampBP(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > MaxBP {
		return MaxBP
	}
	return v
}

// ComputeComposite6D computes the deterministic weighted composite score in [0, 10000]:
// 30% Accuracy + 15% Consistency + 20% Dispute + 15% Predictive + 10% Collaboration + 10% Provenance.
func ComputeComposite6D(acc, cons, disp, pred, collab, prov int64) int64 {
	num := ClampBP(acc)*30 +
		ClampBP(cons)*15 +
		ClampBP(disp)*20 +
		ClampBP(pred)*15 +
		ClampBP(collab)*10 +
		ClampBP(prov)*10
	return ClampBP(num / 100)
}

// NormalizeOntologyID canonicalizes an ontology ID (empty -> "global", lowercase trimmed).
func NormalizeOntologyID(ontID string) string {
	s := strings.ToLower(strings.TrimSpace(ontID))
	if s == "" {
		return GlobalOntologyID
	}
	return s
}

// DealReceiptBinding carries the SPV-verified settlement fields extracted from a nektardr2.*,
// nektarx1.*, or nektarfault1.* evidence token.
type DealReceiptBinding struct {
	Net          string `json:"net"`
	EvidenceKind uint8  `json:"evidenceKind"`
	DealID       string `json:"dealId"`
	ReceiptHash  string `json:"receiptHash"`
	BuyerPub     string `json:"buyerPub"`
	SellerPub    string `json:"sellerPub"`
	OntologyID   string `json:"ontologyId,omitempty"`
	PaymentTxID  string `json:"paymentTxid,omitempty"`
	PaymentVout  uint32 `json:"paymentVout,omitempty"`
	PriceSats    uint64 `json:"priceSats"`
	SettledAt    int64  `json:"settledAt"`
}

// DealReceiptVerifier verifies a serialized nektardr2.*, nektarx1.*, or nektarfault1.* token
// (including on-chain SPV payment proof) and returns its settlement binding.
type DealReceiptVerifier func(evidenceToken string) (*DealReceiptBinding, error)

// TrustThresholds configures the deterministic integer-bps cutoffs compiled into Mangle Datalog.
type TrustThresholds struct {
	MinCompositeBP     int64
	MinAccuracyBP      int64
	MinDisputeBP       int64
	SlashDisputeBP     int64
	MinEigenTrustBP    int64
	MinBondSats        uint64
	MaxSandboxDealSats uint64
	PriorityCollabBP   int64
}

// Normalized fills zero thresholds with safe defaults.
func (t TrustThresholds) Normalized() TrustThresholds {
	if t.MinCompositeBP <= 0 {
		t.MinCompositeBP = DefaultMinCompositeBP
	}
	if t.MinAccuracyBP <= 0 {
		t.MinAccuracyBP = DefaultMinAccuracyBP
	}
	if t.MinDisputeBP <= 0 {
		t.MinDisputeBP = DefaultMinDisputeBP
	}
	if t.SlashDisputeBP <= 0 {
		t.SlashDisputeBP = DefaultSlashDisputeBP
	}
	if t.MinEigenTrustBP <= 0 {
		t.MinEigenTrustBP = DefaultMinEigenTrustBP
	}
	if t.MinBondSats == 0 {
		t.MinBondSats = DefaultMinBondSats
	}
	if t.MaxSandboxDealSats == 0 {
		t.MaxSandboxDealSats = DefaultMaxSandboxDealSats
	}
	if t.PriorityCollabBP <= 0 {
		t.PriorityCollabBP = DefaultPriorityCollabBP
	}
	return t
}

// PeerBondInfo summarizes a peer's on-chain NektarCheckpointBond state for Mangle trust rules.
type PeerBondInfo struct {
	Pub      string `json:"pub"`
	BondSats uint64 `json:"bondSats"`
	Status   string `json:"status"` // active | expired | seized | none
}

// ContradictionRecord records a verified Mangle contradiction attributed to a peer in an ontology.
type ContradictionRecord struct {
	PeerPub    string `json:"peerPub"`
	OntologyID string `json:"ontologyId"`
	Seq        int64  `json:"seq"`
}

// TrustEvaluation holds the derived Mangle stratified Datalog trust decisions for an ontology.
type TrustEvaluation struct {
	OntologyID       string          `json:"ontologyId"`
	TrustedSellers   map[string]bool `json:"trustedSellers"`
	SandboxSellers   map[string]bool `json:"sandboxSellers"`
	PriorityBuyers   map[string]bool `json:"priorityBuyers"`
	SybilOrSlashed   map[string]bool `json:"sybilOrSlashed"`
	SybilOrUntrusted map[string]bool `json:"sybilOrUntrusted"` // alias of SybilOrSlashed for API compatibility
}

// EvaluateSellerAccess classifies whether an autonomous buyer may transact with sellerPub at priceSats.
// Returns ("trusted"|"sandbox"|"blocked", allowed, reason).
func (e *TrustEvaluation) EvaluateSellerAccess(sellerPub string, priceSats uint64, protectedByBondOrZK bool, maxSandboxSats uint64) (string, bool, string) {
	pub := strings.ToLower(strings.TrimSpace(sellerPub))
	if maxSandboxSats == 0 {
		maxSandboxSats = DefaultMaxSandboxDealSats
	}
	if e == nil {
		if protectedByBondOrZK || priceSats <= maxSandboxSats {
			return "sandbox", true, ""
		}
		return "blocked", false, "trust evaluation unavailable for high-value deal"
	}
	if e.SybilOrSlashed[pub] || e.SybilOrUntrusted[pub] {
		return "blocked", false, "seller is slashed, contradicted, or operator-blocked"
	}
	if e.TrustedSellers[pub] {
		return "trusted", true, ""
	}
	if protectedByBondOrZK {
		return "sandbox", true, "covered by active bond or ZK covenant"
	}
	if priceSats <= maxSandboxSats {
		return "sandbox", true, "bounded newcomer sandbox corridor"
	}
	return "blocked", false, "unestablished seller exceeds sandbox sats ceiling without bond or ZK escrow"
}
