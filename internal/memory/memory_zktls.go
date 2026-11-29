package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/zk"
)

// AttestWebOriginInput requests a blind-witnessed TLS 1.3 HTTPS fetch + BN254 PLONK origin proof
// committed into a Nektar Memory Repo shard.
type AttestWebOriginInput struct {
	HubURL       string            `json:"hubUrl"`
	TargetURL    string            `json:"targetUrl"`
	Headers      map[string]string `json:"headers,omitempty"`
	RedactSubstr []string          `json:"redactSubstr,omitempty"`
	Shard        string            `json:"shard,omitempty"`
	Public       bool              `json:"public,omitempty"`
}

// AttestWebOriginResult returns the committed fragment plus its self-verifying zkTLS OriginAttestation.
type AttestWebOriginResult struct {
	Fragment    *RememberResult         `json:"fragment"`
	Attestation *core.OriginAttestation `json:"attestation"`
}

// AttestWebOrigin fetches TargetURL through a blind-witness LightBSV Hub, generates a Gear 1 BN254 PLONK
// zkTLS origin proof (redacting private headers in ZK), and commits both the revealed excerpt and its
// OriginAttestation into shard.
func (s *Service) AttestWebOrigin(ctx context.Context, in AttestWebOriginInput) (*AttestWebOriginResult, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	hubURL := strings.TrimSpace(in.HubURL)
	if hubURL == "" {
		return nil, errors.New("memory: hubUrl is required for blind-witness zkTLS attestation")
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		shard = "attested"
	}
	bindSum := sha256.Sum256([]byte(shard + "|" + strings.TrimSpace(in.TargetURL) + "|" + s.commitAuthorPubHex(ctx)))
	bindHex := hex.EncodeToString(bindSum[:])

	att, _, err := s.ZKEngine().AttestHTTPSOrigin(ctx, zk.AttestHTTPSOpts{
		HubURL:         hubURL,
		TargetURL:      in.TargetURL,
		Headers:        in.Headers,
		RedactSubstr:   in.RedactSubstr,
		CapsuleBindHex: bindHex,
	})
	if err != nil {
		return nil, err
	}
	attJSON, err := json.MarshalIndent(att, "", "  ")
	if err != nil {
		return nil, err
	}
	// Commit the verified excerpt and store the signed OriginAttestation JSON blob alongside it.
	res, err := s.Remember(ctx, RememberInput{
		Shard:         shard,
		Path:          fmt.Sprintf("zktls/%s-%s.origin.json", att.TargetHost, bindHex[:12]),
		MediaType:     "application/vnd.nektar.zktls-origin+json",
		Text:          fmt.Sprintf("%s\n\n%s", att.RevealedResponse, att.TruthNote),
		Blob:          attJSON,
		Class:         "zktls_origin",
		Source:        "zktls:" + att.TargetHost,
		Public:        in.Public,
		CommitMessage: fmt.Sprintf("zktls: origin-witnessed %s (%s)", att.TargetHost, att.CircuitID),
	})
	if err != nil {
		return nil, err
	}
	return &AttestWebOriginResult{
		Fragment:    res,
		Attestation: att,
	}, nil
}

// VerifyOriginAttestation verifies a core.OriginAttestation completely offline against this node's ZK engine.
func (s *Service) VerifyOriginAttestation(ctx context.Context, att *core.OriginAttestation, minWitnesses int) error {
	if s == nil {
		return errors.New("memory: nil service")
	}
	return s.ZKEngine().VerifyOriginAttestation(ctx, att, minWitnesses)
}
