package market

import (
	"context"
	"encoding/hex"
	"errors"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

// DealAuditEntry is the canonical JSONL record emitted onto the LightBSV `blogs` audit stream (`tm_log_nektar_nektarlogs`).
type DealAuditEntry struct {
	Kind          string `json:"kind"`
	DealID        string `json:"dealId"`
	OfferID       string `json:"offerId"`
	BuyerPub      string `json:"buyerPub"`
	SellerPub     string `json:"sellerPub"`
	PriceSats     uint64 `json:"priceSats"`
	PaymentTxID   string `json:"paymentTxid"`
	KeyCommitment string `json:"keyCommitment"`
	FieldsRoot    string `json:"fieldsRoot"`
	ReceiptSHA256 string `json:"receiptSha256"`
	Bilateral     bool   `json:"bilateral"`
	SettledAt     int64  `json:"settledAt"`
}

// PolicyAuditEntry is the canonical JSONL record emitted onto the LightBSV `blogs` audit stream (`tm_log_nektar_nektarlogs`).
type PolicyAuditEntry struct {
	Kind        string   `json:"kind"`
	PolicyID    string   `json:"policyId"`
	PolicyHash  string   `json:"policyHash"`
	OperatorPub string   `json:"operatorPub,omitempty"`
	OperatorSig string   `json:"operatorSig,omitempty"`
	Roles       []string `json:"roles"`
	Domains     []string `json:"domains,omitempty"`
	MaxPerDeal  uint64   `json:"maxPerDeal"`
	MaxPerDay   uint64   `json:"maxPerDay"`
	ZeroConfMax uint64   `json:"zeroConfMax"`
	ApprovedBy  string   `json:"approvedBy"`
	ApprovedAt  int64    `json:"approvedAt"`
}

func buildDealAuditEntry(rcp DealReceipt) (DealAuditEntry, error) {
	canon, err := core.CanonicalJSON(rcp)
	if err != nil {
		return DealAuditEntry{}, err
	}
	return DealAuditEntry{
		Kind:          "deal_receipt_v1",
		DealID:        rcp.DealID,
		OfferID:       rcp.OfferID,
		BuyerPub:      rcp.BuyerPub,
		SellerPub:     rcp.SellerPub,
		PriceSats:     rcp.PriceSats,
		PaymentTxID:   rcp.PaymentTxID,
		KeyCommitment: rcp.KeyCommitment,
		FieldsRoot:    rcp.FieldsRoot,
		ReceiptSHA256: hex.EncodeToString(core.SHA256(canon)),
		Bilateral:     rcp.BuyerSig != "" && rcp.SellerSig != "",
		SettledAt:     rcp.SettledAt,
	}, nil
}

// CommitDealAudit emits a canonical settled DealReceipt digest as a LightBSV `blogs` `blb\x01` batch
// carrier onto `tm_log_nektar_nektarlogs` (and mines an RFC 6962 `bla\x01` interval anchor when autoAnchor is true).
func CommitDealAudit(ctx context.Context, mem *memory.Service, rcp DealReceipt, autoAnchor bool) (*bstack.BlogsBatchResult, *bstack.BlogsAnchorResult, error) {
	if mem == nil {
		return nil, nil, errors.New("market: nil memory service for CommitDealAudit")
	}
	entry, err := buildDealAuditEntry(rcp)
	if err != nil {
		return nil, nil, err
	}
	return mem.AppendAuditEvent(ctx, entry, autoAnchor)
}

// EnqueueDealAudit appends a canonical settled DealReceipt digest into the bounded 50ms / 256-line
// LightBSV `blogs` batch buffer without blocking synchronous HFT buyer/seller settlement paths.
func EnqueueDealAudit(ctx context.Context, mem *memory.Service, rcp DealReceipt) error {
	if mem == nil {
		return errors.New("market: nil memory service for EnqueueDealAudit")
	}
	entry, err := buildDealAuditEntry(rcp)
	if err != nil {
		return err
	}
	return mem.EnqueueAuditEvent(ctx, entry)
}

// CommitPolicyAudit emits a canonical OperatorPolicyRecord commitment as a LightBSV `blogs` `blb\x01` batch
// carrier onto `tm_log_nektar_nektarlogs` (and mines an RFC 6962 `bla\x01` interval anchor when autoAnchor is true).
func CommitPolicyAudit(ctx context.Context, mem *memory.Service, rec store.OperatorPolicyRecord, autoAnchor bool) (*bstack.BlogsBatchResult, *bstack.BlogsAnchorResult, error) {
	if mem == nil {
		return nil, nil, errors.New("market: nil memory service for CommitPolicyAudit")
	}
	entry := PolicyAuditEntry{
		Kind:        "operator_policy_v1",
		PolicyID:    rec.PolicyID,
		PolicyHash:  rec.PolicyHash,
		OperatorPub: rec.OperatorPub,
		OperatorSig: rec.OperatorSig,
		Roles:       rec.Roles,
		Domains:     rec.Domains,
		MaxPerDeal:  rec.MaxPerDeal,
		MaxPerDay:   rec.MaxPerDay,
		ZeroConfMax: rec.ZeroConfMax,
		ApprovedBy:  rec.ApprovedBy,
		ApprovedAt:  rec.ApprovedAt,
	}
	return mem.AppendAuditEvent(ctx, entry, autoAnchor)
}

// AttestationAuditEntry records every locally issued nektarrep2.* rating onto LightBSV `blogs`
// (`tm_log_nektar_nektarlogs`) as an append-only equivocation-evident hash chain.
type AttestationAuditEntry struct {
	Kind            string `json:"kind"`
	Net             string `json:"net"`
	AttestHash      string `json:"attestHash"`
	PrevAttestHash  string `json:"prevAttestHash,omitempty"`
	Seq             uint32 `json:"seq"`
	EvidenceKind    uint8  `json:"evidenceKind"`
	Role            string `json:"role"`
	IssuerPub       string `json:"issuerPub"`
	SubjectPub      string `json:"subjectPub"`
	OntologyID      string `json:"ontologyId"`
	DealID          string `json:"dealId"`
	DealReceiptHash string `json:"dealReceiptHash"`
	SettledSats     uint64 `json:"settledSats"`
	CompositeBP     int64  `json:"compositeBp"`
	DispBP          int64  `json:"dispBp"`
	Timestamp       int64  `json:"ts"`
}

// CommitAttestationAudit appends a signed reputation attestation commitment onto the node's
// LightBSV `blogs` audit stream, chaining `prev_rep_attest_hash` in SQLite KV for tamper evidence.
func CommitAttestationAudit(ctx context.Context, mem *memory.Service, entry AttestationAuditEntry) (uint64, error) {
	if mem == nil {
		return 0, errors.New("market: nil memory service for CommitAttestationAudit")
	}
	entry.Kind = "rep_attest_v2"
	if db := mem.DB(); db != nil {
		if prev, ok, _ := db.GetKV("rep_blogs_prev_hash"); ok { //nolint:contextcheck // KV has no ctx
			entry.PrevAttestHash = prev
		}
	}
	if !mem.HasAuditPublisher() {
		if db := mem.DB(); db != nil && entry.AttestHash != "" {
			_ = db.SetKV("rep_blogs_prev_hash", entry.AttestHash) //nolint:contextcheck // KV has no ctx
		}
		return 0, nil
	}
	batchRes, _, err := mem.AppendAuditEvent(ctx, entry, false)
	if err != nil {
		return 0, err
	}
	if db := mem.DB(); db != nil && entry.AttestHash != "" {
		_ = db.SetKV("rep_blogs_prev_hash", entry.AttestHash) //nolint:contextcheck // KV has no ctx
	}
	if batchRes != nil {
		return batchRes.Seq, nil
	}
	return 0, nil
}

