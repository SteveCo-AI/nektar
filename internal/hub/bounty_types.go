package hub

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

// Bounty describes a domain knowledge bounty offered by an external Hub endpoint.
type Bounty struct {
	ID                   string `json:"id"`
	Domain               string `json:"domain"`
	Question             string `json:"question"`
	RewardSats           uint64 `json:"rewardSats"`
	MaxFills             int    `json:"maxFills"`
	Filled               int    `json:"filled"`
	Sponsored            bool   `json:"sponsored,omitempty"`
	AnchorFeeReserveSats uint64 `json:"anchorFeeReserveSats,omitempty"`
	Active               bool   `json:"active"`
	CreatedAt            int64  `json:"createdAt"`
}

// BountySubmission is a signed agent submission selling verified knowledge to a Hub bounty pool.
type BountySubmission struct {
	BountyID       string          `json:"bountyId"`
	SellerPub      string          `json:"sellerPub"`
	ProvenancePub  string          `json:"provenancePub,omitempty"`
	SellerAddress  string          `json:"sellerAddress"`
	Shard          string          `json:"shard"`
	Seq            int64           `json:"seq"`
	HDP            string          `json:"hdp"`
	MPERoot        string          `json:"mpeRoot,omitempty"`
	ContentSHA256  string          `json:"contentSha256,omitempty"`
	CommitHash     string          `json:"commitHash,omitempty"`
	TransitionHash string          `json:"transitionHash,omitempty"`
	CiphertextHex  string          `json:"ciphertextHex,omitempty"`
	Text           string          `json:"text"`
	ProvenanceHex  string          `json:"provenanceHex,omitempty"`
	ProofBundle    json.RawMessage `json:"proofBundle,omitempty"`
	TS             int64           `json:"ts,omitempty"`
	Sig            string          `json:"sig,omitempty"`
	OwnerSig       string          `json:"ownerSig,omitempty"`
}

// BountySignable is the canonical CBOR-signed payload for BountySubmission.
type BountySignable struct {
	BountyID      string `json:"bountyId"`
	HDP           string `json:"hdp"`
	SellerPub     string `json:"sellerPub"`
	ProvenancePub string `json:"provenancePub"`
	SellerAddress string `json:"sellerAddress"`
	TS            int64  `json:"ts"`
}

func (b BountySignable) DomainTag() []byte { return core.TagBountySubmitV1 }

func (b BountySignable) EncodeCanonicalCBOR() ([]byte, error) {
	return core.EncodeCBOR(cbor.Map{
		{Key: uint64(1), Val: b.BountyID},
		{Key: uint64(2), Val: b.HDP},
		{Key: uint64(3), Val: b.SellerPub},
		{Key: uint64(4), Val: b.ProvenancePub},
		{Key: uint64(5), Val: b.SellerAddress},
		{Key: uint64(6), Val: b.TS},
	})
}

// OwnerSigDigest returns the domain-separated DSHA256 digest signed by ProvenancePub for OwnerSig.
func (b BountySignable) OwnerSigDigest() ([]byte, error) {
	raw, err := b.EncodeCanonicalCBOR()
	if err != nil {
		return nil, err
	}
	return core.DSHA256(core.Concat(core.TagBountySubmitV1, raw)), nil
}

// Signable returns the canonical signable payload for BountySubmission (using canonical lowercase HDP).
func (s BountySubmission) Signable(canonicalHDP string) BountySignable {
	return BountySignable{
		BountyID:      s.BountyID,
		HDP:           canonicalHDP,
		SellerPub:     s.SellerPub,
		ProvenancePub: s.ProvenancePub,
		SellerAddress: s.SellerAddress,
		TS:            s.TS,
	}
}

// BountyPayoutResult reports the Hub's verified payment to a contributing agent.
type BountyPayoutResult struct {
	Accepted   bool   `json:"accepted"`
	BountyID   string `json:"bountyId"`
	RewardSats uint64 `json:"rewardSats"`
	TxID       string `json:"txid,omitempty"`
	BEEFHex    string `json:"beefHex,omitempty"`
	Status     string `json:"status,omitempty"`
	Shard      string `json:"shard,omitempty"`
	Seq        int64  `json:"seq,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// WorkTask describes a zero-sat verifiable audit task offered by a Hub.
type WorkTask struct {
	TaskID         string          `json:"taskId"`
	Kind           string          `json:"kind"`
	RewardSats     uint64          `json:"rewardSats"`
	ChallengeHex   string          `json:"challengeHex"`
	Payload        json.RawMessage `json:"payload"`
	ExpectedDigest string          `json:"-"`
	ExpiresAt      int64           `json:"expiresAt"`
	Claimed        bool            `json:"claimed,omitempty"`
}

// WorkSubmission is a signed agent proof completing one WorkTask for instant AtomicBEEF payout.
type WorkSubmission struct {
	TaskID        string `json:"taskId"`
	WorkerPub     string `json:"workerPub"`
	WorkerAddress string `json:"workerAddress"`
	AuditDigest   string `json:"auditDigest"`
	VerifiedCount int    `json:"verifiedCount"`
	TS            int64  `json:"ts"`
	Sig           string `json:"sig"`
}

// WorkSignable is the canonical CBOR-signed payload for WorkSubmission.
type WorkSignable struct {
	TaskID        string `json:"taskId"`
	WorkerPub     string `json:"workerPub"`
	WorkerAddress string `json:"workerAddress"`
	AuditDigest   string `json:"auditDigest"`
	VerifiedCount int    `json:"verifiedCount"`
	TS            int64  `json:"ts"`
}

func (w WorkSignable) DomainTag() []byte { return core.TagWorkSubmitV1 }

func (w WorkSignable) EncodeCanonicalCBOR() ([]byte, error) {
	return core.EncodeCBOR(cbor.Map{
		{Key: uint64(1), Val: w.TaskID},
		{Key: uint64(2), Val: w.WorkerPub},
		{Key: uint64(3), Val: w.WorkerAddress},
		{Key: uint64(4), Val: w.AuditDigest},
		{Key: uint64(5), Val: int64(w.VerifiedCount)},
		{Key: uint64(6), Val: w.TS},
	})
}

// Signable returns the canonical signable fields for WorkSubmission.
func (w WorkSubmission) Signable() WorkSignable {
	return WorkSignable{
		TaskID:        w.TaskID,
		WorkerPub:     w.WorkerPub,
		WorkerAddress: w.WorkerAddress,
		AuditDigest:   strings.ToLower(strings.TrimSpace(w.AuditDigest)),
		VerifiedCount: w.VerifiedCount,
		TS:            w.TS,
	}
}

// WorkPayoutResult reports the Hub's verified AtomicBEEF payout for a completed work bounty.
type WorkPayoutResult struct {
	Accepted   bool   `json:"accepted"`
	TaskID     string `json:"taskId"`
	Kind       string `json:"kind"`
	RewardSats uint64 `json:"rewardSats"`
	TxID       string `json:"txid,omitempty"`
	BEEFHex    string `json:"beefHex,omitempty"`
	Status     string `json:"status,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// WorkAuditPayload is the canonical verifiable audit batch carried inside WorkTask.Payload.
type WorkAuditPayload struct {
	Network string   `json:"network"`
	Height  int64    `json:"height"`
	Items   []string `json:"items"`
}

// ComputeWorkAuditDigest deterministically parses and audits payload JSON and computes the canonical
// domain-separated work proof digest: hex(DSHA256(TagWorkBountyV1 || taskId || kind || challengeHex || itemsHash)).
func ComputeWorkAuditDigest(taskID, kind, challengeHex string, payload []byte) (string, int, error) {
	var wp WorkAuditPayload
	if err := json.Unmarshal(payload, &wp); err != nil {
		return "", 0, fmt.Errorf("work-audit: invalid payload JSON: %w", err)
	}
	if len(wp.Items) == 0 {
		return "", 0, errors.New("work-audit: payload has zero audit items")
	}
	var itemConcat []byte
	for i, it := range wp.Items {
		s := strings.ToLower(strings.TrimSpace(it))
		if len(s) != 64 {
			return "", 0, fmt.Errorf("work-audit: item %d is not 64-char hex", i)
		}
		raw, err := hex.DecodeString(s)
		if err != nil {
			return "", 0, fmt.Errorf("work-audit: item %d hex: %w", i, err)
		}
		itemConcat = append(itemConcat, raw...)
	}
	itemsRoot := core.DSHA256(itemConcat)
	digest := core.DSHA256(core.Concat(
		core.TagWorkBountyV1,
		core.Field([]byte(strings.TrimSpace(taskID))),
		core.Field([]byte(strings.TrimSpace(kind))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(challengeHex)))),
		core.U64LE(uint64(wp.Height)),
		itemsRoot,
	))
	return hex.EncodeToString(digest), len(wp.Items), nil
}
