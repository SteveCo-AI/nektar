package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ceddsa "github.com/consensys/gnark-crypto/ecc/bn254/twistededwards/eddsa"

	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// SetZKEngine attaches a shared *zk.Engine (e.g. with persistent ~/.nektar/zk SRS/key cache) to the memory Service.
func (s *Service) SetZKEngine(eng *zk.Engine) {
	if s == nil {
		return
	}
	s.zkMu.Lock()
	s.zkEng = eng
	s.zkMu.Unlock()
}

// ZKEngine returns the attached *zk.Engine, lazily initializing one for s's network and NEKTAR_DATA_DIR if unset.
func (s *Service) ZKEngine() *zk.Engine {
	if s == nil {
		return nil
	}
	s.zkMu.Lock()
	defer s.zkMu.Unlock()
	if s.zkEng != nil {
		return s.zkEng
	}
	netName := "memory"
	if s.port != nil {
		netName = s.port.Network()
	}
	dataDir := strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR"))
	s.zkEng = zk.NewEngine(zk.EngineConfig{
		DataDir: dataDir,
		Network: netName,
		SRS: zk.SRSConfig{
			DataDir:        dataDir,
			Network:        netName,
			AllowSynthetic: netName != "main" && netName != "mainnet",
		},
	})
	return s.zkEng
}

// ZKClearanceInput supplies an authority-signed BabyJubjub clearance credential & holder secret for private ZK receipts.
type ZKClearanceInput struct {
	HolderSecretHex string                `json:"holderSecretHex,omitempty"`
	Credential      *clearance.Credential `json:"credential,omitempty"`
	RequiredLevel   uint8                 `json:"requiredLevel,omitempty"`
}

// ProveMembershipClearance generates a BN254 PLONK AnchoredMembershipAndClearance proof against the
// BSV-anchored batch ZKRoot of (shard, seq), persists the proof to zk_proofs, and returns (envelope, nullifierHex).
//
//nolint:revive // exported service method signature
func (s *Service) ProveMembershipClearance(
	ctx context.Context,
	shard string,
	seq int64,
	holderSecret *big.Int,
	cred *clearance.Credential,
	requiredLevel uint8,
	queryID string,
) (*zk.ProofEnvelope, string, error) {
	if s == nil || s.db == nil {
		return nil, "", errors.New("memory: store unavailable")
	}
	if !s.ZKEngine().Enabled() {
		return nil, "", zk.ErrZKExperimentalDisabled
	}
	f, err := s.db.GetFragment(shard, seq)
	if err != nil {
		return nil, "", fmt.Errorf("memory: load fragment %s#%d: %w", shard, seq, err)
	}
	if f.BatchN < 0 || f.ZKLeaf == "" {
		return nil, "", fmt.Errorf("memory: fragment %s#%d is not anchored with v2 ZKRoot", shard, seq)
	}
	anchor, err := s.db.GetAnchor(shard, f.BatchN)
	if err != nil || anchor.ZKRoot == "" {
		return nil, "", fmt.Errorf("memory: anchor %s batch %d missing v2 ZKRoot", shard, f.BatchN)
	}
	zkLeavesHex, err := s.db.ListBatchZKLeaves(shard, f.BatchN)
	if err != nil || len(zkLeavesHex) == 0 {
		return nil, "", fmt.Errorf("memory: load batch ZK leaves (%s#%d): %w", shard, f.BatchN, err)
	}
	leaves := make([]fr.Element, len(zkLeavesHex))
	for i, lh := range zkLeavesHex {
		lf, pErr := poseidon2.HexToFr(lh)
		if pErr != nil {
			return nil, "", pErr
		}
		leaves[i] = lf
	}
	tree, err := poseidon2.BuildTree(leaves)
	if err != nil {
		return nil, "", err
	}
	if !strings.EqualFold(poseidon2.FrToHex(tree.Root()), anchor.ZKRoot) {
		return nil, "", errors.New("memory: rebuilt batch ZKRoot mismatches stored anchor")
	}
	if f.ZKIndex < 0 || f.ZKIndex >= len(leaves) {
		return nil, "", fmt.Errorf("memory: invalid fragment ZKIndex %d", f.ZKIndex)
	}
	plain := f.Data
	if len(plain) == 0 && (f.LatticeEpoch > 0 || f.BorgGroup != "") {
		if opened, ok := s.openFragmentPlaintext(ctx, f, openPlaintextOpts{
			principal: ownerPrincipal(),
			callerPub: s.port.IdentityPubHex(),
		}); ok {
			plain = opened
		}
	}
	leafMeta, recomputedLeaf := s.ComputeFragmentZKLeaf(f, plain)
	if !strings.EqualFold(poseidon2.FrToHex(recomputedLeaf), f.ZKLeaf) {
		return nil, "", errors.New("memory: fragment plaintext/meta does not match anchored ZKLeaf")
	}
	incProof, err := tree.Prove(uint64(f.ZKIndex))
	if err != nil {
		return nil, "", err
	}
	qID32 := sha256.Sum256([]byte("nektar:zk:query:" + queryID))
	env, nullHex, err := s.ZKEngine().ProveMembershipClearance(ctx, zk.MembershipClearanceProveRequest{
		ZKRoot:         tree.Root(),
		BatchSize:      tree.Size(),
		ZKLeaf:         leaves[f.ZKIndex],
		LeafMeta:       leafMeta,
		InclusionProof: incProof,
		HolderSecret:   holderSecret,
		Credential:     cred,
		RequiredLevel:  requiredLevel,
		NowUnix:        uint64(time.Now().Unix()),
		QueryID32:      qID32,
	})
	if err != nil {
		return nil, "", err
	}
	if pubJSON, mErr := json.Marshal(env.PublicInputsHex); mErr == nil {
		if err := s.db.SaveZKProof(store.ZKProofRecord{
			CommitHex:        env.CommitHex,
			CircuitID:        env.CircuitID,
			Scheme:           env.Scheme,
			ProofBytes:       env.ProofBytes,
			PublicInputsJSON: pubJSON,
			AnchorCommitTxID: anchor.TxID,
			CreatedAt:        time.Now().Unix(),
		}); err != nil {
			log.Printf("memory/zk: persist proof audit %s: %v", env.CommitHex, err)
		}
	}
	return env, nullHex, nil
}

// VerifyAndConsumeMembershipClearance verifies a BN254 PLONK AnchoredMembershipAndClearance proof and
// atomically consumes its anti-replay nullifier in SQLite (failing closed on replay).
func (s *Service) VerifyAndConsumeMembershipClearance(
	ctx context.Context,
	env *zk.ProofEnvelope,
	want zk.MembershipClearanceExpectedPublic,
	queryID string,
) error {
	if s == nil || s.db == nil {
		return errors.New("memory: store unavailable")
	}
	if err := s.ZKEngine().VerifyMembershipClearance(ctx, env, want); err != nil {
		return err
	}
	ok, err := s.db.ConsumeZKNullifier(want.NullifierHex, queryID, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("memory: consume ZK nullifier: %w", err)
	}
	if !ok {
		return errors.New("memory: ZK nullifier replay rejected (already consumed)")
	}
	return nil
}

// ParseZKAtomText parses a canonical ground binary atom `pred(subj, obj)` (e.g. `eligible("alice", "loan")`).
func ParseZKAtomText(text string) (pred, subj, obj string, ok bool) {
	t := strings.TrimSpace(text)
	t = strings.TrimSuffix(t, ".")
	open := strings.IndexByte(t, '(')
	closeIdx := strings.LastIndexByte(t, ')')
	if open <= 0 || closeIdx != len(t)-1 {
		return "", "", "", false
	}
	pred = strings.TrimSpace(t[:open])
	args := strings.Split(t[open+1:closeIdx], ",")
	if len(args) != 2 {
		return "", "", "", false
	}
	subj = strings.Trim(strings.TrimSpace(args[0]), `"'`)
	obj = strings.Trim(strings.TrimSpace(args[1]), `"'`)
	if pred == "" || subj == "" || obj == "" {
		return "", "", "", false
	}
	return pred, subj, obj, true
}

// ComputeZKAtomFr computes the canonical BN254 Poseidon2 AtomCommit for `pred(subj, obj)`.
func ComputeZKAtomFr(pred, subj, obj string) fr.Element {
	return circuits.AtomCommit(
		poseidon2.HashTagToFr("nektar:zk:pred:"+pred),
		poseidon2.HashTagToFr("nektar:zk:ent:"+subj),
		poseidon2.HashTagToFr("nektar:zk:ent:"+obj),
	)
}

// RegisterTrustedZKAuthority pins a trusted 32-byte BabyJubjub EdDSA clearance authority pubkey hex
// for §13 ZK memory-access attestations (validating point encoding fail-closed).
func (s *Service) RegisterTrustedZKAuthority(pubHex string) error {
	clean := strings.ToLower(strings.TrimSpace(pubHex))
	raw, err := hex.DecodeString(clean)
	if err != nil || len(raw) == 0 {
		return errors.New("memory: invalid BabyJubjub authority pubkey hex")
	}
	var pub ceddsa.PublicKey
	if _, err := pub.SetBytes(raw); err != nil {
		return fmt.Errorf("memory: invalid BabyJubjub authority point: %w", err)
	}
	s.zkMu.Lock()
	if s.trustedZKAuths == nil {
		s.trustedZKAuths = make(map[string]bool)
	}
	s.trustedZKAuths[clean] = true
	s.zkMu.Unlock()
	return nil
}

// TrustedZKAuthorities returns all pinned BabyJubjub authority pubkey hexes from Service config and NEKTAR_ZK_AUTHORITY_PUB.
func (s *Service) TrustedZKAuthorities() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(hx string) {
		c := strings.ToLower(strings.TrimSpace(hx))
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if s != nil {
		s.zkMu.Lock()
		for k := range s.trustedZKAuths {
			add(k)
		}
		s.zkMu.Unlock()
	}
	for _, part := range strings.Split(os.Getenv("NEKTAR_ZK_AUTHORITY_PUB"), ",") {
		add(part)
	}
	return out
}

// IsTrustedZKAuthority reports whether authorityPubHex is in the pinned trusted authority set (§13).
func (s *Service) IsTrustedZKAuthority(authorityPubHex string) bool {
	want := strings.ToLower(strings.TrimSpace(authorityPubHex))
	if want == "" {
		return false
	}
	for _, ap := range s.TrustedZKAuthorities() {
		if ap == want {
			return true
		}
	}
	return false
}

type resolvedZKCitation struct {
	ref    reasoning.FragmentRef
	frag   store.FragmentRecord
	anchor store.BatchAnchor
}

func (s *Service) resolveAllAnchoredZKCitations(refs []reasoning.FragmentRef) ([]resolvedZKCitation, error) {
	if len(refs) == 0 {
		return nil, errors.New("memory: private ZK mode requires at least one anchored citation")
	}
	seen := make(map[reasoning.FragmentRef]bool, len(refs))
	var out []resolvedZKCitation
	for _, r := range refs {
		if seen[r] {
			continue
		}
		seen[r] = true
		f, err := s.db.GetFragment(r.Shard, r.Seq)
		if err != nil {
			return nil, fmt.Errorf("memory: private ZK citation %s#%d missing: %w", r.Shard, r.Seq, err)
		}
		if f.BatchN < 0 || f.ZKLeaf == "" {
			return nil, fmt.Errorf("memory: private ZK mode requires every cited fragment (%s#%d) to be anchored with v2 ZKRoot", r.Shard, r.Seq)
		}
		a, aErr := s.db.GetAnchor(r.Shard, f.BatchN)
		if aErr != nil || a.ZKRoot == "" {
			return nil, fmt.Errorf("memory: cited anchor %s batch %d missing v2 ZKRoot", r.Shard, f.BatchN)
		}
		out = append(out, resolvedZKCitation{ref: r, frag: f, anchor: a})
	}
	return out, nil
}

func (s *Service) resolvePrivateReceiptClearance(in GroundedAnswerInput, cites []resolvedZKCitation) (*big.Int, *clearance.Credential, uint8, error) {
	// Paper §13: clearance MUST be certified by a pinned trusted authority — never self-issued via ephemeral keygen!
	if in.ZKClearance == nil || in.ZKClearance.Credential == nil || strings.TrimSpace(in.ZKClearance.HolderSecretHex) == "" {
		return nil, nil, 0, errors.New("memory: private ZK mode requires an explicit authority-signed zkClearance credential (§13)")
	}
	cred := in.ZKClearance.Credential
	if err := clearance.Verify(cred); err != nil {
		return nil, nil, 0, fmt.Errorf("memory: invalid zkClearance credential signature: %w", err)
	}
	if !s.IsTrustedZKAuthority(cred.AuthorityPubHex) {
		return nil, nil, 0, fmt.Errorf("memory: zkClearance authority %s is not in trusted authority set", cred.AuthorityPubHex)
	}
	if s.IsKeyRevoked(cred.AuthorityPubHex) {
		return nil, nil, 0, fmt.Errorf("memory: zkClearance authority %s has been revoked (§19)", cred.AuthorityPubHex)
	}
	if s.IsKeyRevoked(cred.HolderPubXHex) {
		return nil, nil, 0, errors.New("memory: zkClearance holder credential has been revoked (§19)")
	}
	hsBytes, err := hex.DecodeString(strings.TrimSpace(in.ZKClearance.HolderSecretHex))
	if err != nil || len(hsBytes) == 0 {
		return nil, nil, 0, errors.New("memory: invalid zkClearance.holderSecretHex")
	}
	holderSecret := new(big.Int).SetBytes(hsBytes)
	hPt, err := clearance.HolderKeyFromSecret(holderSecret)
	if err != nil {
		return nil, nil, 0, err
	}
	if !strings.EqualFold(poseidon2.FrToHex(hPt.X), cred.HolderPubXHex) || !strings.EqualFold(poseidon2.FrToHex(hPt.Y), cred.HolderPubYHex) {
		return nil, nil, 0, errors.New("memory: zkClearance holderSecret does not match credential holderPub")
	}
	reqLevel := in.ZKClearance.RequiredLevel
	for _, c := range cites {
		if cred.ShardScope != "*" && cred.ShardScope != c.ref.Shard {
			return nil, nil, 0, fmt.Errorf("memory: zkClearance scope %q does not cover cited shard %q", cred.ShardScope, c.ref.Shard)
		}
		if c.frag.Level > 255 {
			return nil, nil, 0, fmt.Errorf("memory: fragment level %d exceeds uint8 ZK clearance range", c.frag.Level)
		}
		if c.frag.Level > 0 && uint8(c.frag.Level) > reqLevel {
			reqLevel = uint8(c.frag.Level)
		}
	}
	if cred.Level < reqLevel {
		return nil, nil, 0, fmt.Errorf("memory: zkClearance level %d < required citation level %d", cred.Level, reqLevel)
	}
	return holderSecret, cred, reqLevel, nil
}

// attachPrivateZKAttestation generates real BN254 PLONK proofs against EVERY cited fragment's BSV-anchored
// ZKRoot under a pinned trusted authority credential (§13), attaches rcp.ZKAttestations, and strips raw
// plaintext citations so external verifiers verify recorded+anchored provenance without seeing private content.
// Honesty Rule: rcp.TruthNote is ALWAYS preserved verbatim.
func (s *Service) attachPrivateZKAttestation(
	ctx context.Context,
	in GroundedAnswerInput,
	rcp *reasoning.Receipt,
	refs []reasoning.FragmentRef,
) error {
	if !s.ZKEngine().Enabled() {
		return zk.ErrZKExperimentalDisabled
	}
	cites, err := s.resolveAllAnchoredZKCitations(refs)
	if err != nil {
		return err
	}
	holderSecret, cred, _, err := s.resolvePrivateReceiptClearance(in, cites)
	if err != nil {
		return err
	}

	attestations := make([]reasoning.ZKAttestation, 0, len(cites)+1)
	for idx, c := range cites {
		queryID := fmt.Sprintf("rcpt:%s:%d:%d:%s:%d", rcp.GroundingReportHash, rcp.Timestamp, idx, c.ref.Shard, c.ref.Seq)
		env, _, _, pErr := s.ProveMembershipClearanceV2(ctx, c.ref.Shard, c.ref.Seq, holderSecret, cred, queryID)
		if pErr != nil {
			return fmt.Errorf("memory: generate private ZK v2 receipt proof [%d] (%s#%d): %w", idx, c.ref.Shard, c.ref.Seq, pErr)
		}
		headTxID := s.latestShardAnchorTxID(c.ref.Shard)
		if headTxID == "" {
			headTxID = c.anchor.TxID
		}
		attestations = append(attestations, reasoning.ZKAttestation{
			CircuitID:        env.CircuitID,
			Scheme:           env.Scheme,
			ProofCommit:      env.CommitHex,
			PublicInputsHash: zk.ComputePublicInputsHash(env.PublicInputsHex),
			AnchorCommitTxID: headTxID,
			VerificationTier: "gear1-plonk",
		})
	}
	if derivAtt, dErr := s.maybeProveReceiptPrivateDerivationV2(ctx, rcp, cites, holderSecret, cred); dErr != nil {
		return fmt.Errorf("memory: generate private ZK v2 derivation proof: %w", dErr)
	} else if derivAtt != nil {
		attestations = append(attestations, *derivAtt)
	}

	rcp.ZKAttestations = attestations
	rcp.ZKAttestation = &attestations[0]
	// Redact private fragment pointers & raw derivation steps from external receipt; keep TruthNote intact!
	rcp.FragmentRefs = nil
	rcp.Derivations = nil
	rcp.GroundedClaims = nil
	rcp.GroundingTier = "zk-private-anchored"
	rcp.TruthNote = reasoning.TruthNote
	return nil
}

// verifyReceiptZKAttestation cryptographically verifies every ZKAttestation in rcp against the stored proof
// artifacts in zk_proofs (fail-closed on missing proof, untrusted authority, hash mismatch, or invalid proof).
func (s *Service) verifyReceiptZKAttestation(ctx context.Context, rcp *reasoning.Receipt, out *ReceiptVerification) bool {
	if rcp == nil || (rcp.ZKAttestation == nil && len(rcp.ZKAttestations) == 0) {
		return true
	}
	atts := rcp.ZKAttestations
	if len(atts) == 0 && rcp.ZKAttestation != nil {
		atts = []reasoning.ZKAttestation{*rcp.ZKAttestation}
	}
	if rcp.ZKAttestation != nil && len(rcp.ZKAttestations) > 0 && rcp.ZKAttestation.ProofCommit != rcp.ZKAttestations[0].ProofCommit {
		out.Verdict = "red"
		out.OK = false
		out.Reason = "ZK primary attestation mismatches zkAttestations[0]"
		return false
	}
	seenNullifiers := make(map[string]bool, len(atts))
	for i := range atts {
		if !s.verifySingleReceiptZKAttestation(ctx, &atts[i], seenNullifiers, out) {
			return false
		}
	}
	out.ZKVerified = true
	return true
}

func (s *Service) verifySingleReceiptZKAttestation(ctx context.Context, att *reasoning.ZKAttestation, seenNulls map[string]bool, out *ReceiptVerification) bool {
	out.ZKCircuitID = att.CircuitID
	out.ZKTier = att.VerificationTier

	rec, err := s.db.GetZKProof(att.ProofCommit)
	if err != nil || rec == nil {
		out.Verdict = "red"
		out.OK = false
		out.Reason = fmt.Sprintf("ZK proof artifact %s not found", att.ProofCommit)
		return false
	}
	var pubHex []string
	if err := json.Unmarshal(rec.PublicInputsJSON, &pubHex); err != nil {
		out.Verdict = "red"
		out.OK = false
		out.Reason = "corrupt ZK proof publicInputsJson"
		return false
	}
	if rec.CircuitID != att.CircuitID || rec.Scheme != att.Scheme {
		out.Verdict = "red"
		out.OK = false
		out.Reason = "ZK proof circuitId/scheme mismatch"
		return false
	}
	if gotCommit := zk.ComputeProofCommit(rec.CircuitID, rec.Scheme, rec.ProofBytes, pubHex); !strings.EqualFold(gotCommit, att.ProofCommit) {
		out.Verdict = "red"
		out.OK = false
		out.Reason = "ZK proof artifact commitHex mismatch (tampered)"
		return false
	}
	if gotPubHash := zk.ComputePublicInputsHash(pubHex); !strings.EqualFold(gotPubHash, att.PublicInputsHash) {
		out.Verdict = "red"
		out.OK = false
		out.Reason = "ZK proof publicInputsHash mismatch"
		return false
	}
	if !s.verifyReceiptZKPublicBindings(att, rec.CircuitID, pubHex, seenNulls, out) {
		return false
	}
	env := &zk.ProofEnvelope{
		CircuitID:       rec.CircuitID,
		Scheme:          rec.Scheme,
		ProofBytes:      rec.ProofBytes,
		PublicInputsHex: pubHex,
		CommitHex:       rec.CommitHex,
	}
	switch rec.Scheme {
	case zk.SchemePLONKBN254:
		if vErr := s.ZKEngine().VerifyPLONK(ctx, env); vErr != nil {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("ZK PLONK proof verification failed: %v", vErr)
			return false
		}
	case zk.SchemeGroth16BN254:
		if vErr := s.ZKEngine().VerifyOnChainVerdict(env); vErr != nil {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("ZK Groth16 proof verification failed: %v", vErr)
			return false
		}
	default:
		out.Verdict = "red"
		out.OK = false
		out.Reason = fmt.Sprintf("unsupported ZK proof scheme %q", rec.Scheme)
		return false
	}
	return true
}

func (s *Service) verifyReceiptZKPublicBindings(
	att *reasoning.ZKAttestation,
	circuitID string,
	pubHex []string,
	seenNulls map[string]bool,
	out *ReceiptVerification,
) bool {
	fail := func(reason string) bool {
		out.Verdict = "red"
		out.OK = false
		out.Reason = reason
		return false
	}
	if circuitID == zk.CircuitMembershipClearanceV2 || circuitID == zk.CircuitPrivateDerivationV2 {
		return s.verifyV2ReceiptZKPublicBindings(att, circuitID, pubHex, seenNulls, out)
	}
	if att.AnchorCommitTxID != "" {
		anc, found, aErr := s.db.GetAnchorByTxID(att.AnchorCommitTxID)
		if aErr != nil || !found {
			return fail(fmt.Sprintf("ZK anchor txid %s not found", att.AnchorCommitTxID))
		}
		if anc.ZKRoot == "" {
			return fail(fmt.Sprintf("ZK anchor txid %s missing v2 ZKRoot", att.AnchorCommitTxID))
		}
		switch circuitID {
		case zk.CircuitMembershipClearance, zk.CircuitPrivateDerivation:
			if len(pubHex) < 2 {
				return fail("ZK proof publicInputs truncated")
			}
			if !strings.EqualFold(anc.ZKRoot, pubHex[0]) {
				return fail("ZK proof ZKRoot mismatches anchored batch ZKRoot")
			}
			var bsFr fr.Element
			bsFr.SetUint64(uint64(anc.Size))
			if !strings.EqualFold(poseidon2.FrToHex(bsFr), pubHex[1]) {
				return fail("ZK proof BatchSize mismatches anchored batch size")
			}
		case zk.CircuitOnChainVerdict:
			if len(pubHex) < 5 {
				return fail("ZK verdict proof publicInputs truncated")
			}
			if !strings.EqualFold(anc.ZKRoot, pubHex[3]) {
				return fail("ZK verdict ZKRoot mismatches anchored batch ZKRoot")
			}
		}
	}
	if circuitID == zk.CircuitMembershipClearance {
		if len(pubHex) != 10 {
			return fail("ZK membership+clearance publicInputs count != 10")
		}
		// Paper §13: fail closed unless the proof's authorityPub matches at least one pinned trusted authority!
		trusted := s.TrustedZKAuthorities()
		if len(trusted) == 0 {
			return fail("ZK membership+clearance receipt cannot verify: no trusted ZK clearance authority pinned")
		}
		matchedAuth := false
		for _, pinnedAuth := range trusted {
			authRaw, dErr := hex.DecodeString(pinnedAuth)
			if dErr != nil {
				continue
			}
			var authPub ceddsa.PublicKey
			if _, pErr := authPub.SetBytes(authRaw); pErr != nil {
				continue
			}
			if strings.EqualFold(poseidon2.FrToHex(authPub.A.X), pubHex[3]) &&
				strings.EqualFold(poseidon2.FrToHex(authPub.A.Y), pubHex[4]) {
				if s.IsKeyRevoked(pinnedAuth) {
					return fail("ZK receipt authorityPub has been revoked in §19 SMT")
				}
				matchedAuth = true
				break
			}
		}
		if !matchedAuth {
			return fail("ZK receipt authorityPub does not match any pinned trusted authority")
		}
		nullRaw := strings.ToLower(strings.TrimSpace(pubHex[9]))
		if seenNulls != nil {
			if seenNulls[nullRaw] {
				return fail("ZK receipt duplicate nullifier within multi-citation receipt")
			}
			seenNulls[nullRaw] = true
		}
		nullKey := "zk_rcpt_null:" + nullRaw
		var existingRcp string
		if okKV, _ := s.db.GetJSON(nullKey, &existingRcp); okKV && existingRcp != "" && out.ReceiptHash != "" && !strings.EqualFold(existingRcp, out.ReceiptHash) {
			return fail("ZK receipt nullifier replay detected across distinct receipts")
		}
		if out.ReceiptHash != "" {
			_ = s.db.SetJSON(nullKey, out.ReceiptHash)
		}
	}
	return true
}
