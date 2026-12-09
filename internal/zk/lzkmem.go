package zk

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const lzkMemPrefix = "LZKMEM1("

// LZKMemStatement represents a well-formed proof term Pi_j in the decidable formal grammar
// L_{ZKMem} = { Pi_j | Pi_j |- (h_j in M_n) /\ (l_q >= l_j) } (arXiv:2506.13246 §13 Eq. 839).
// It encodes a zero-level-leakage BN254 PLONK proof against the shard-wide head ZKSuperRoot M_n.
type LZKMemStatement struct {
	ZKSuperRootHex       string         `json:"zkSuperRootHex"`
	TotalBatches         uint64         `json:"totalBatches"`
	SaltedScopeCommitHex string         `json:"saltedScopeCommitHex"`
	AuthorityPubHex      string         `json:"authorityPubHex"`
	NowUnix              uint64         `json:"nowUnix"`
	QueryID32            [32]byte       `json:"-"`
	QueryIDHex           string         `json:"queryIdHex"`
	NullifierHex         string         `json:"nullifierHex"`
	Envelope             *ProofEnvelope `json:"envelope"`
}

// NewLZKMemStatement constructs a canonical L_{ZKMem} statement from a V2 membership+clearance proof envelope.
func NewLZKMemStatement(
	env *ProofEnvelope,
	want MembershipClearanceV2ExpectedPublic,
) (*LZKMemStatement, error) {
	if env == nil || env.CircuitID != CircuitMembershipClearanceV2 || env.Scheme != SchemePLONKBN254 {
		return nil, errors.New("zk/lzkmem: envelope must be a BN254 PLONK membership_clearance_v2 proof")
	}
	if len(env.ProofBytes) == 0 || len(env.PublicInputsHex) != 9 {
		return nil, errors.New("zk/lzkmem: invalid membership_clearance_v2 proof payload")
	}
	if want.TotalBatches == 0 {
		return nil, errors.New("zk/lzkmem: totalBatches must be >= 1")
	}
	st := &LZKMemStatement{
		ZKSuperRootHex:       strings.ToLower(strings.TrimSpace(want.ZKSuperRootHex)),
		TotalBatches:         want.TotalBatches,
		SaltedScopeCommitHex: strings.ToLower(strings.TrimSpace(want.SaltedScopeCommitHex)),
		AuthorityPubHex:      strings.ToLower(strings.TrimSpace(want.AuthorityPubHex)),
		NowUnix:              want.NowUnix,
		QueryID32:            want.QueryID32,
		QueryIDHex:           hex.EncodeToString(want.QueryID32[:]),
		NullifierHex:         strings.ToLower(strings.TrimSpace(want.NullifierHex)),
		Envelope:             env,
	}
	if _, err := ParseLZKMem(st.Format()); err != nil {
		return nil, err
	}
	return st, nil
}

// Format serializes st into the compact decidable grammar term:
// LZKMEM1(<superRoot>,<totalBatches>,<saltedScope>,<authorityPub>,<nowUnix>,<queryIdHex>,<nullifier>,<proofB64>;<pub0>|...|<pub8>)
func (s *LZKMemStatement) Format() string {
	if s == nil || s.Envelope == nil {
		return ""
	}
	proofB64 := base64.RawURLEncoding.EncodeToString(s.Envelope.ProofBytes)
	pubs := strings.Join(s.Envelope.PublicInputsHex, "|")
	return fmt.Sprintf(
		"LZKMEM1(%s,%d,%s,%s,%d,%s,%s,%s;%s)",
		strings.ToLower(strings.TrimSpace(s.ZKSuperRootHex)),
		s.TotalBatches,
		strings.ToLower(strings.TrimSpace(s.SaltedScopeCommitHex)),
		strings.ToLower(strings.TrimSpace(s.AuthorityPubHex)),
		s.NowUnix,
		strings.ToLower(strings.TrimSpace(s.QueryIDHex)),
		strings.ToLower(strings.TrimSpace(s.NullifierHex)),
		proofB64,
		pubs,
	)
}

// ParseLZKMem deterministically parses and validates a well-formed formula in L_{ZKMem} (§13).
func ParseLZKMem(wff string) (*LZKMemStatement, error) {
	clean := strings.TrimSpace(wff)
	if !strings.HasPrefix(clean, lzkMemPrefix) || !strings.HasSuffix(clean, ")") {
		return nil, errors.New("zk/lzkmem: malformed LZKMEM1(...) term")
	}
	inner := clean[len(lzkMemPrefix) : len(clean)-1]
	semiIdx := strings.IndexByte(inner, ';')
	if semiIdx <= 0 {
		return nil, errors.New("zk/lzkmem: missing public-inputs separator ';'")
	}
	headFields := strings.Split(inner[:semiIdx], ",")
	if len(headFields) != 8 {
		return nil, fmt.Errorf("zk/lzkmem: expected 8 header fields, got %d", len(headFields))
	}
	pubFields := strings.Split(inner[semiIdx+1:], "|")
	if len(pubFields) != 9 {
		return nil, fmt.Errorf("zk/lzkmem: expected 9 canonical public inputs, got %d", len(pubFields))
	}
	if _, err := ValidatePublicInputsCanonical(pubFields); err != nil {
		return nil, fmt.Errorf("zk/lzkmem: non-canonical public inputs: %w", err)
	}
	totalBatches, err := strconv.ParseUint(headFields[1], 10, 64)
	if err != nil || totalBatches == 0 {
		return nil, errors.New("zk/lzkmem: invalid totalBatches")
	}
	nowUnix, err := strconv.ParseUint(headFields[4], 10, 64)
	if err != nil {
		return nil, errors.New("zk/lzkmem: invalid nowUnix")
	}
	qBytes, err := hex.DecodeString(headFields[5])
	if err != nil || len(qBytes) != 32 {
		return nil, errors.New("zk/lzkmem: invalid 32-byte queryIdHex")
	}
	var qID32 [32]byte
	copy(qID32[:], qBytes)
	if _, err := hex.DecodeString(headFields[3]); err != nil || len(headFields[3]) == 0 {
		return nil, errors.New("zk/lzkmem: invalid authorityPubHex")
	}
	proofBytes, err := base64.RawURLEncoding.DecodeString(headFields[7])
	if err != nil || len(proofBytes) == 0 {
		return nil, errors.New("zk/lzkmem: invalid base64url proof payload")
	}
	env := &ProofEnvelope{
		CircuitID:       CircuitMembershipClearanceV2,
		Scheme:          SchemePLONKBN254,
		ProofBytes:      proofBytes,
		PublicInputsHex: pubFields,
		CommitHex:       ComputeProofCommit(CircuitMembershipClearanceV2, SchemePLONKBN254, proofBytes, pubFields),
	}
	return &LZKMemStatement{
		ZKSuperRootHex:       strings.ToLower(headFields[0]),
		TotalBatches:         totalBatches,
		SaltedScopeCommitHex: strings.ToLower(headFields[2]),
		AuthorityPubHex:      strings.ToLower(headFields[3]),
		NowUnix:              nowUnix,
		QueryID32:            qID32,
		QueryIDHex:           strings.ToLower(headFields[5]),
		NullifierHex:         strings.ToLower(headFields[6]),
		Envelope:             env,
	}, nil
}

// ExpectedPublic extracts the strongly typed V2 verifier expectation bound by s.
func (s *LZKMemStatement) ExpectedPublic() MembershipClearanceV2ExpectedPublic {
	return MembershipClearanceV2ExpectedPublic{
		ZKSuperRootHex:       s.ZKSuperRootHex,
		TotalBatches:         s.TotalBatches,
		SaltedScopeCommitHex: s.SaltedScopeCommitHex,
		AuthorityPubHex:      s.AuthorityPubHex,
		NowUnix:              s.NowUnix,
		QueryID32:            s.QueryID32,
		NullifierHex:         s.NullifierHex,
	}
}

// VerifyLZKMem parses a decidable L_{ZKMem} proof term and cryptographically verifies Pi_j |- (h_j in M_n) /\ (l_q >= l_j) (§13).
func (e *Engine) VerifyLZKMem(ctx context.Context, wff string, pinnedAuthorityPubHex string) (*LZKMemStatement, error) {
	stmt, err := ParseLZKMem(wff)
	if err != nil {
		return nil, err
	}
	if pinnedAuthorityPubHex != "" && !strings.EqualFold(stmt.AuthorityPubHex, strings.TrimSpace(pinnedAuthorityPubHex)) {
		return nil, errors.New("zk/lzkmem: statement authorityPub mismatches pinned authority")
	}
	if err := e.VerifyMembershipClearanceV2(ctx, stmt.Envelope, stmt.ExpectedPublic()); err != nil {
		return nil, err
	}
	return stmt, nil
}
