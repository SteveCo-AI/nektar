package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

var tagZKTLSWitnessV1 = []byte("nektar/zktls-witness/v1")

// TLSRecordCommitment commits to one TLS 1.3 application_data (0x17) encrypted record witnessed
// blindly on the wire by a LightBSV Hub (without ever seeing TLS keys or plaintext).
type TLSRecordCommitment struct {
	SeqNum           uint64 `json:"seqNum"`
	CiphertextSHA256 string `json:"ciphertextSha256"` // 32B hex SHA-256 of TLS 1.3 record payload (excluding 16B AEAD tag)
	ByteLen          int    `json:"byteLen"`          // plaintext/ciphertext byte length (excluding 16B tag)
}

// ZKTLSWitnessAttestation is a LightBSV Hub's signed blind witness statement over a proxied TLS 1.3 session.
// It proves the target host SNI, negotiated cipher suite, timestamp, and exact ciphertext records seen on the wire.
type ZKTLSWitnessAttestation struct {
	Version         int                   `json:"v"`
	SessionID       string                `json:"sessionId"`
	TargetHost      string                `json:"targetHost"`
	TargetPort      int                   `json:"targetPort"`
	CipherSuite     uint16                `json:"cipherSuite"` // e.g. 0x1303 = TLS_CHACHA20_POLY1305_SHA256
	TimestampUnix   int64                 `json:"timestampUnix"`
	ReqRecords      []TLSRecordCommitment `json:"reqRecords"`
	RespRecords     []TLSRecordCommitment `json:"respRecords"`
	HubPubHex       string                `json:"hubPubHex"`
	SignatureDERHex string                `json:"signatureDerHex,omitempty"`
}

// SignableDigest computes the canonical domain-separated DSHA-256 digest signed by the witnessing Hub.
func (a ZKTLSWitnessAttestation) SignableDigest() ([]byte, error) {
	unsigned := a
	unsigned.SignatureDERHex = ""
	canon, err := CanonicalJSON(unsigned)
	if err != nil {
		return nil, err
	}
	return DSHA256(Concat(tagZKTLSWitnessV1, canon)), nil
}

// DigestHex returns the canonical SHA-256 hex digest of the signed attestation (for multi-Hub quorum commitments).
func (a ZKTLSWitnessAttestation) DigestHex() (string, error) {
	canon, err := CanonicalJSON(a)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// VerifyZKTLSWitnessAttestation verifies the Hub's strict compressed pubkey and low-S DER ECDSA signature offline.
func VerifyZKTLSWitnessAttestation(a ZKTLSWitnessAttestation) error {
	if a.Version != 1 {
		return fmt.Errorf("zktls: unsupported witness attestation version %d", a.Version)
	}
	if strings.TrimSpace(a.TargetHost) == "" || strings.TrimSpace(a.SessionID) == "" {
		return errors.New("zktls: witness attestation missing host or sessionId")
	}
	if len(a.ReqRecords) == 0 || len(a.RespRecords) == 0 {
		return errors.New("zktls: witness attestation missing request/response ciphertext records")
	}
	pub, _, err := ParseStrictCompressedPubKey(strings.ToLower(strings.TrimSpace(a.HubPubHex)))
	if err != nil {
		return fmt.Errorf("zktls: witness hubPubHex invalid: %w", err)
	}
	sig, err := ParseStrictLowSDER(strings.ToLower(strings.TrimSpace(a.SignatureDERHex)))
	if err != nil {
		return fmt.Errorf("zktls: witness signature invalid: %w", err)
	}
	digest, err := a.SignableDigest()
	if err != nil {
		return err
	}
	if !sig.Verify(digest, pub) {
		return errors.New("zktls: witness hub ECDSA signature verification failed")
	}
	return nil
}

// OriginAttestation bundles one or more LightBSV Hub blind witness attestations with a verified
// Gear 1 BN254 PLONK proof (`zktls_origin_v1`) proving redacted HTTP request + response plaintext
// match the Hub-witnessed TLS 1.3 ciphertext records.
type OriginAttestation struct {
	Version          int                       `json:"v"`
	CircuitID        string                    `json:"circuitId"` // "zktls_origin_v1"
	Scheme           string                    `json:"scheme"`    // "plonk-bn254-v1"
	TargetHost       string                    `json:"targetHost"`
	RevealedRequest  string                    `json:"revealedRequest"`  // redacted request line/host
	RevealedResponse string                    `json:"revealedResponse"` // redacted response excerpt
	ReqRecordSeq     uint64                    `json:"reqRecordSeq"`
	RespRecordSeq    uint64                    `json:"respRecordSeq"`
	ReqBlockOffset   uint32                    `json:"reqBlockOffset"`
	RespBlockOffset  uint32                    `json:"respBlockOffset"`
	ReqNonceHex      string                    `json:"reqNonceHex"`
	RespNonceHex     string                    `json:"respNonceHex"`
	ReqRecordCipher  []byte                    `json:"reqRecordCipher"`
	RespRecordCipher []byte                    `json:"respRecordCipher"`
	CapsuleBindHex   string                    `json:"capsuleBindHex"`
	ProofBytes       []byte                    `json:"proofBytes"`
	PublicInputsHex  []string                  `json:"publicInputsHex"`
	Witnesses        []ZKTLSWitnessAttestation `json:"witnesses"`
	TruthNote        string                    `json:"truthNote"`
}

// FormatOriginTruthNote builds an honest, non-exaggerated TruthNote for origin-witnessed knowledge.
func FormatOriginTruthNote(host string, ts int64, hubPubs []string) string {
	shortHubs := make([]string, 0, len(hubPubs))
	for _, h := range hubPubs {
		if len(h) > 12 {
			shortHubs = append(shortHubs, h[:12]+"...")
		} else if h != "" {
			shortHubs = append(shortHubs, h)
		}
	}
	return fmt.Sprintf(
		"Origin-witnessed: excerpt served over TLS 1.3 by %s at unix %d (blind-witnessed by %d hub(s) [%s], zkTLS PLONK verified). Proves TLS origin & non-tampering, never objective truth of the remote server.",
		host, ts, len(shortHubs), strings.Join(shortHubs, ", "),
	)
}
