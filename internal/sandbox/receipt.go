package sandbox

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	// ExecutionReceiptPrefix identifies a signed offline-verifiable WASM skill execution receipt.
	ExecutionReceiptPrefix = "nektarx1."
)

var (
	tagExecReceiptV1 = []byte("nektar/exec-receipt/v1")
	tagExecReceiptV2 = []byte("nektar/exec-receipt/v2")
)

// ExecutionReceipt cryptographically attests to one Cedar-gated wazero skill invocation.
// Version 2 additionally binds version lineage (SkillVersion, CommitHash), real BSV settlement
// (PaymentTxID, PaidSats, PaymentMined, SellerPubHex), and optional hardware TEE attestation fields.
type ExecutionReceipt struct {
	Version             int      `json:"v"`
	Network             string   `json:"network,omitempty"`
	CapsuleHash         string   `json:"capsuleHash,omitempty"`
	SkillName           string   `json:"skillName"`
	SkillVersion        string   `json:"skillVersion,omitempty"`
	CommitHash          string   `json:"commitHash,omitempty"`
	WasmSHA256          string   `json:"wasmSha256"`
	ManifestSHA256      string   `json:"manifestSha256"`
	InputSHA256         string   `json:"inputSha256"`
	OutputSHA256        string   `json:"outputSha256"`
	Tier                int      `json:"tier"`
	CedarDecisionHashes []string `json:"cedarDecisionHashes,omitempty"`
	PaymentTxID         string   `json:"paymentTxid,omitempty"`
	PaymentVout         uint32   `json:"paymentVout,omitempty"`
	PaymentBEEFHex      string   `json:"paymentBeefHex,omitempty"`
	PayeePubHex         string   `json:"payeePubHex,omitempty"`
	PayeeSigDERHex      string   `json:"payeeSigHex,omitempty"`
	PaidSats            uint64   `json:"paidSats,omitempty"`
	PaymentMined        bool     `json:"paymentMined,omitempty"`
	BuyerPubHex         string   `json:"buyerPubHex,omitempty"`
	SellerPubHex        string   `json:"sellerPubHex,omitempty"`
	InputMemoryRoot     string   `json:"inputMemoryRoot,omitempty"`
	InputFragmentLeaves []string `json:"inputFragmentLeaves,omitempty"`
	TEEScheme           string   `json:"teeScheme,omitempty"`         // Reserved for PR 2 ("amd-sev-snp-v1")
	TEEMeasurementHex   string   `json:"teeMeasurementHex,omitempty"` // Reserved for PR 2
	TEEReportB64        string   `json:"teeReportB64,omitempty"`      // Reserved for PR 2
	ElapsedMs           int64    `json:"elapsedMs"`
	Timestamp           int64    `json:"timestamp"`
	ExecutorPubHex      string   `json:"executorPubHex"`
	SignatureDERHex     string   `json:"signatureDerHex,omitempty"`
}

// SignableDigest returns the domain-separated DSHA-256 digest over the unsigned receipt.
// PayeePubHex and PayeeSigDERHex are excluded (just like DealReceiptDigest) so the seller can attach
// a derived BRC-29 payee proof-of-control over the signed digest without mutating the digest.
func (r ExecutionReceipt) SignableDigest() ([]byte, error) {
	unsigned := r
	unsigned.SignatureDERHex = ""
	unsigned.PayeePubHex = ""
	unsigned.PayeeSigDERHex = ""
	canon, err := core.CanonicalJSON(unsigned)
	if err != nil {
		return nil, err
	}
	tag := tagExecReceiptV1
	if r.Version >= 2 {
		tag = tagExecReceiptV2
	}
	return core.DSHA256(core.Concat(tag, canon)), nil
}

// EncodeToken serializes a signed ExecutionReceipt into a portable `nektarx1.<b64url>` token.
func (r ExecutionReceipt) EncodeToken() (string, error) {
	canon, err := core.CanonicalJSON(r)
	if err != nil {
		return "", err
	}
	return ExecutionReceiptPrefix + base64.RawURLEncoding.EncodeToString(canon), nil
}

// VerifyExecutionReceipt decodes and cryptographically verifies a `nektarx1.*` receipt token offline.
func VerifyExecutionReceipt(token string) (*ExecutionReceipt, error) {
	trimmed := strings.TrimSpace(token)
	if !strings.HasPrefix(trimmed, ExecutionReceiptPrefix) {
		return nil, errors.New("sandbox: invalid execution receipt prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(trimmed, ExecutionReceiptPrefix))
	if err != nil {
		return nil, fmt.Errorf("sandbox: decode execution receipt: %w", err)
	}
	var r ExecutionReceipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("sandbox: parse execution receipt: %w", err)
	}
	if (r.Version != 1 && r.Version != 2) || r.WasmSHA256 == "" || r.ExecutorPubHex == "" || r.SignatureDERHex == "" {
		return nil, errors.New("sandbox: incomplete or unsupported execution receipt")
	}
	if r.InputSHA256 == "" || r.OutputSHA256 == "" {
		return nil, errors.New("sandbox: execution receipt missing input/output sha256")
	}
	digest, err := r.SignableDigest()
	if err != nil {
		return nil, err
	}
	if err := verifyStrictECDSA(r.AuthorOrExecutorPub(), digest, r.SignatureDERHex); err != nil {
		return nil, fmt.Errorf("sandbox: execution receipt signature invalid: %w", err)
	}
	return &r, nil
}

// VerifyExecutionReceiptForNetwork verifies a `nektarx1.*` receipt token and hard-rejects receipts
// minted on another BSV network (including missing network on mainnet/testnet) with core.ErrCrossNetworkArtifact.
func VerifyExecutionReceiptForNetwork(token, expectedNetwork string) (*ExecutionReceipt, error) {
	rec, err := VerifyExecutionReceipt(token)
	if err != nil {
		return nil, err
	}
	want := core.NormalizeNetwork(expectedNetwork)
	got := core.NormalizeNetwork(rec.Network)
	if (want == "main" || want == "testnet") && got != want {
		return nil, fmt.Errorf("%w: box receipt network %q does not match verifier network %q", core.ErrCrossNetworkArtifact, got, want)
	}
	if want != "" && want != "memory" && got != "" && got != "memory" && want != got {
		return nil, fmt.Errorf("%w: box receipt network %q does not match verifier network %q", core.ErrCrossNetworkArtifact, got, want)
	}
	return rec, nil
}

// AuthorOrExecutorPub returns the normalized hex public key of the executing node.
func (r ExecutionReceipt) AuthorOrExecutorPub() string {
	return strings.ToLower(strings.TrimSpace(r.ExecutorPubHex))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
