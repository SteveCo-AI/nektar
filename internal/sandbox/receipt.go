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

var tagExecReceiptV1 = []byte("nektar/exec-receipt/v1")

// ExecutionReceipt cryptographically attests to one Cedar-gated wazero skill invocation.
type ExecutionReceipt struct {
	Version             int      `json:"v"`
	CapsuleHash         string   `json:"capsuleHash,omitempty"`
	SkillName           string   `json:"skillName"`
	WasmSHA256          string   `json:"wasmSha256"`
	ManifestSHA256      string   `json:"manifestSha256"`
	InputSHA256         string   `json:"inputSha256"`
	OutputSHA256        string   `json:"outputSha256"`
	Tier                int      `json:"tier"`
	CedarDecisionHashes []string `json:"cedarDecisionHashes,omitempty"`
	ElapsedMs           int64    `json:"elapsedMs"`
	Timestamp           int64    `json:"timestamp"`
	ExecutorPubHex      string   `json:"executorPubHex"`
	SignatureDERHex     string   `json:"signatureDerHex,omitempty"`
}

// SignableDigest returns the domain-separated DSHA-256 digest over the unsigned receipt.
func (r ExecutionReceipt) SignableDigest() ([]byte, error) {
	unsigned := r
	unsigned.SignatureDERHex = ""
	canon, err := core.CanonicalJSON(unsigned)
	if err != nil {
		return nil, err
	}
	return core.DSHA256(core.Concat(tagExecReceiptV1, canon)), nil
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
	if r.Version != 1 || r.WasmSHA256 == "" || r.ExecutorPubHex == "" || r.SignatureDERHex == "" {
		return nil, errors.New("sandbox: incomplete execution receipt")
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

// AuthorOrExecutorPub returns the normalized hex public key of the executing node.
func (r ExecutionReceipt) AuthorOrExecutorPub() string {
	return strings.ToLower(strings.TrimSpace(r.ExecutorPubHex))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
