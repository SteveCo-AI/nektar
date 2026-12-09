package contracts

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/bsv-blockchain/go-sdk/script"

	"github.com/kryptokrates/nektar/internal/core"
)

//go:embed artifacts/*.json artifacts/*.json.gz
var artifactsFS embed.FS

func readEmbeddedArtifactBytes(name string) ([]byte, error) {
	if raw, err := artifactsFS.ReadFile("artifacts/" + name + ".json"); err == nil {
		return raw, nil
	}
	gzRaw, err := artifactsFS.ReadFile("artifacts/" + name + ".json.gz")
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzRaw))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

// Artifact represents a compiled Rúnar Bitcoin Script covenant artifact.
type Artifact struct {
	Version         string `json:"version"`
	CompilerVersion string `json:"compilerVersion"`
	ContractName    string `json:"contractName"`
	Script          string `json:"script"`
}

// CovenantID uniquely identifies a compiled covenant artifact on the wire.
type CovenantID struct {
	ArtifactID string `json:"artifactId"`
	ScriptHash string `json:"scriptHash"`
}

var (
	artifactMu        sync.RWMutex
	artifactCache     = make(map[string]*Artifact)
	patchedAnchorCode []byte
)

func loadPatchedAnchorCode() ([]byte, error) {
	artifactMu.RLock()
	if len(patchedAnchorCode) > 0 {
		c := patchedAnchorCode
		artifactMu.RUnlock()
		return c, nil
	}
	artifactMu.RUnlock()

	art, err := LoadFullArtifact("NektarAnchor")
	if err != nil {
		return nil, err
	}
	code, err := BuildCodePart(art, nil)
	if err != nil {
		return nil, fmt.Errorf("contracts: patch NektarAnchor codeSepIndexSlots: %w", err)
	}
	artifactMu.Lock()
	patchedAnchorCode = code
	artifactMu.Unlock()
	return code, nil
}

// CompactAnchorTag marks Nektar's compact LightBSV PushDrop state-token anchor (`nk\x01`):
// `<0x03 "nk\x01"> <statePayload> OP_2DROP OP_DUP OP_HASH160 <ownerPKH20> OP_EQUALVERIFY OP_CHECKSIG`
// (~222 bytes vs 2,612 bytes for full Rúnar OP_PUSH_TX NektarAnchor — ~7x cheaper genesis, ~14x cheaper append).
var CompactAnchorTag = []byte{'n', 'k', 0x01}

func isRunarNektarAnchorScript(scriptBytes []byte) bool {
	patched, err := loadPatchedAnchorCode()
	if err != nil || len(patched) == 0 {
		return false
	}
	return len(scriptBytes) > len(patched) && core.EqualBytes(scriptBytes[:len(patched)], patched) && scriptBytes[len(patched)] == 0x6a
}

// IsCompactAnchorScript reports whether scriptBytes is a canonical compact LightBSV `nk\x01` PushDrop anchor.
func IsCompactAnchorScript(scriptBytes []byte) bool {
	_, err := DecodeCompactAnchor(scriptBytes)
	return err == nil
}

// IsSpendableNektarAnchorScript reports whether scriptBytes carries either a compact LightBSV
// `nk\x01` state-token anchor or a codeSepIndex-patched Rúnar NektarAnchor v4 covenant script.
func IsSpendableNektarAnchorScript(scriptBytes []byte) bool {
	return IsCompactAnchorScript(scriptBytes) || isRunarNektarAnchorScript(scriptBytes)
}

// LoadArtifact reads and caches an embedded Rúnar JSON artifact by contract name (e.g. "NektarAnchor").
func LoadArtifact(name string) (*Artifact, error) {
	artifactMu.RLock()
	if a, ok := artifactCache[name]; ok {
		artifactMu.RUnlock()
		return a, nil
	}
	artifactMu.RUnlock()

	raw, err := readEmbeddedArtifactBytes(name)
	if err != nil {
		return nil, fmt.Errorf("contracts: load %s: %w", name, err)
	}
	var a Artifact
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("contracts: parse %s: %w", name, err)
	}
	artifactMu.Lock()
	artifactCache[name] = &a
	artifactMu.Unlock()
	return &a, nil
}

// ID returns the canonical wire CovenantID for an artifact.
func (a *Artifact) ID() CovenantID {
	h := sha256.Sum256([]byte(a.Script))
	return CovenantID{
		ArtifactID: a.ContractName + "@" + a.Version,
		ScriptHash: hex.EncodeToString(h[:]),
	}
}

// ListArtifacts returns all embedded production covenant names.
func ListArtifacts() []string {
	return []string{
		"NektarAnchor",
		"NektarAutomaton",
		"DisclosureSale",
		"NektarAgentVault",
		"NektarCheckpointBond",
		"ClaimVerdict",
		"NektarGrothClaim",
	}
}

// AnchorState is the on-chain state committed in a NektarAnchor locking script.
type AnchorState struct {
	Shard     string `json:"shard"`
	OwnerPub  string `json:"ownerPub"`
	OwnerPKH  []byte `json:"ownerPkh"`
	N         uint64 `json:"n"`
	Size      uint64 `json:"size"`
	R         []byte `json:"R"`
	Rp        []byte `json:"Rp"`
	StateHash []byte `json:"stateHash"` // Q_n: consensus-enforced epistemic automaton state hash
	MmrRoot   []byte `json:"mmrRoot"`   // O(log N) MMR root over R_0..R_n
	Tag       []byte `json:"tag"`
	Metanet   bool   `json:"metanet"`
}

func encodeAnchorStatePayload(st AnchorState) ([]byte, error) {
	ownerPubBytes, err := hex.DecodeString(st.OwnerPub)
	if err != nil || len(ownerPubBytes) != 33 {
		return nil, errors.New("contracts: ownerPub must be 33-byte compressed hex")
	}
	if len(st.R) != 32 || len(st.Rp) != 32 || len(st.StateHash) != 32 || len(st.MmrRoot) != 32 || len(st.OwnerPKH) != 20 {
		return nil, errors.New("contracts: invalid R/Rp/stateHash/mmrRoot/ownerPkh lengths")
	}
	if !st.Metanet {
		return nil, errors.New("contracts: NektarAnchor requires Metanet=true")
	}
	tag := st.Tag
	if len(tag) == 0 {
		tag = core.TagRPrime
	}
	if !core.EqualBytes(tag, core.TagRPrime) {
		return nil, errors.New("contracts: NektarAnchor requires canonical TagRPrime")
	}
	state := make([]byte, 0, 5+33+8+8+32+32+32+32+1+len(tag)+1+20)
	state = append(state, 0x04)
	state = append(state, core.MetaFlag...)
	state = append(state, ownerPubBytes...)
	state = append(state, core.U64LE(st.N)...)
	state = append(state, core.U64LE(st.Size)...)
	state = append(state, st.R...)
	state = append(state, st.Rp...)
	state = append(state, st.StateHash...)
	state = append(state, st.MmrRoot...)
	state = append(state, byte(len(tag)))
	state = append(state, tag...)
	state = append(state, byte(len(st.OwnerPKH)))
	state = append(state, st.OwnerPKH...)
	return state, nil
}

func decodeAnchorStatePayload(suffix []byte) (*AnchorState, error) {
	if len(suffix) < 5 || suffix[0] != 0x04 || !core.EqualBytes(suffix[1:5], core.MetaFlag) {
		return nil, errors.New("contracts: NektarAnchor requires canonical META flag prefix")
	}
	suffix = suffix[5:]
	// Layout: ownerPub(33) | n(8) | size(8) | R(32) | Rp(32) | StateHash(32) | MmrRoot(32) | tagLen(1) | tag | pkhLen(1) | pkh
	if len(suffix) < 179 {
		return nil, errors.New("contracts: anchor state suffix too short")
	}
	ownerPub := suffix[0:33]
	if ownerPub[0] != 0x02 && ownerPub[0] != 0x03 {
		return nil, errors.New("contracts: invalid compressed ownerPub")
	}
	n := binary.LittleEndian.Uint64(suffix[33:41])
	size := binary.LittleEndian.Uint64(suffix[41:49])
	r := append([]byte(nil), suffix[49:81]...)
	rp := append([]byte(nil), suffix[81:113]...)
	stateHash := append([]byte(nil), suffix[113:145]...)
	mmrRoot := append([]byte(nil), suffix[145:177]...)
	tagLen := int(suffix[177])
	if 178+tagLen+1 > len(suffix) {
		return nil, errors.New("contracts: truncated anchor tag")
	}
	tag := append([]byte(nil), suffix[178:178+tagLen]...)
	pkhOff := 178 + tagLen
	pkhLen := int(suffix[pkhOff])
	if pkhLen != 20 || pkhOff+1+pkhLen != len(suffix) {
		return nil, errors.New("contracts: invalid ownerPkh length (must be 20 bytes)")
	}
	pkh := append([]byte(nil), suffix[pkhOff+1:]...)
	if !core.EqualBytes(tag, core.TagRPrime) {
		return nil, errors.New("contracts: unexpected anchor domain tag (TagRPrime required)")
	}
	return &AnchorState{
		Shard:     core.ShardIDFromPubkey(ownerPub),
		OwnerPub:  hex.EncodeToString(ownerPub),
		OwnerPKH:  pkh,
		N:         n,
		Size:      size,
		R:         r,
		Rp:        rp,
		StateHash: stateHash,
		MmrRoot:   mmrRoot,
		Tag:       tag,
		Metanet:   true,
	}, nil
}

// EncodeCompactAnchorLockingScript builds Nektar's compact LightBSV `nk\x01` PushDrop state-token
// locking script (~222 bytes, ~42 sat genesis fee @ 100 sat/kB, Paper 009 & Paper 016):
// `<0x03 "nk\x01"> <statePayload> OP_2DROP OP_DUP OP_HASH160 <ownerPKH20> OP_EQUALVERIFY OP_CHECKSIG`.
func EncodeCompactAnchorLockingScript(st AnchorState) (*script.Script, error) {
	state, err := encodeAnchorStatePayload(st)
	if err != nil {
		return nil, err
	}
	s := &script.Script{}
	if err := s.AppendPushData(CompactAnchorTag); err != nil {
		return nil, err
	}
	if err := s.AppendPushData(state); err != nil {
		return nil, err
	}
	if err := s.AppendOpcodes(script.Op2DROP, script.OpDUP, script.OpHASH160); err != nil {
		return nil, err
	}
	if err := s.AppendPushData(st.OwnerPKH); err != nil {
		return nil, err
	}
	if err := s.AppendOpcodes(script.OpEQUALVERIFY, script.OpCHECKSIG); err != nil {
		return nil, err
	}
	return s, nil
}

// DecodeCompactAnchor decodes and validates a canonical compact LightBSV `nk\x01` PushDrop anchor script.
func DecodeCompactAnchor(scriptBytes []byte) (*AnchorState, error) {
	// Expected exact structure:
	// 0x03 "nk\x01" | pushdata(state) | OP_2DROP(0x6d) OP_DUP(0x76) OP_HASH160(0xa9) 0x14 <pkh20> OP_EQUALVERIFY(0x88) OP_CHECKSIG(0xac)
	const p2pkhTailLen = 26 // 1 (OP_2DROP) + 25 (P2PKH)
	if len(scriptBytes) < 4+184+p2pkhTailLen {
		return nil, errors.New("contracts: script too short for compact nk01 anchor")
	}
	if scriptBytes[0] != 0x03 || !core.EqualBytes(scriptBytes[1:4], CompactAnchorTag) {
		return nil, errors.New("contracts: missing compact nk01 anchor tag")
	}
	sc := script.Script(scriptBytes)
	ops, err := sc.ParseOps()
	if err != nil || len(ops) != 8 {
		return nil, errors.New("contracts: invalid compact nk01 anchor opcode layout")
	}
	if !core.EqualBytes(ops[0].Data, CompactAnchorTag) ||
		ops[2].Op != script.Op2DROP ||
		ops[3].Op != script.OpDUP ||
		ops[4].Op != script.OpHASH160 ||
		len(ops[5].Data) != 20 ||
		ops[6].Op != script.OpEQUALVERIFY ||
		ops[7].Op != script.OpCHECKSIG {
		return nil, errors.New("contracts: non-canonical compact nk01 PushDrop+P2PKH script")
	}
	st, err := decodeAnchorStatePayload(ops[1].Data)
	if err != nil {
		return nil, err
	}
	if !core.EqualBytes(ops[5].Data, st.OwnerPKH) {
		return nil, errors.New("contracts: compact nk01 P2PKH lock does not match state ownerPkh")
	}
	return st, nil
}

// EncodeAnchorLockingScript builds the L1-spendable Rúnar OP_PUSH_TX NektarAnchor locking script:
// <patched NektarAnchor code> OP_RETURN [0x04 "META"] <genesisOwner33> <n_le8> <size_le8> <R32> <Rp32> <StateHash32> <MmrRoot32> <len(tag)><tag> <len(pkh)><pkh>
func EncodeAnchorLockingScript(st AnchorState) (*script.Script, error) {
	codeBytes, err := loadPatchedAnchorCode()
	if err != nil {
		return nil, err
	}
	state, err := encodeAnchorStatePayload(st)
	if err != nil {
		return nil, err
	}
	full := make([]byte, 0, len(codeBytes)+1+len(state))
	full = append(full, codeBytes...)
	full = append(full, 0x6a) // OP_RETURN state separator
	full = append(full, state...)
	s := script.Script(full)
	return &s, nil
}

// DecodeNektarAnchor decodes and validates either a compact LightBSV `nk\x01` PushDrop state-token
// anchor or a canonical L1-spendable META Rúnar NektarAnchor locking script.
func DecodeNektarAnchor(scriptBytes []byte) (*AnchorState, error) {
	if len(scriptBytes) >= 4 && scriptBytes[0] == 0x03 && core.EqualBytes(scriptBytes[1:4], CompactAnchorTag) {
		return DecodeCompactAnchor(scriptBytes)
	}
	codePatched, err := loadPatchedAnchorCode()
	if err != nil {
		return nil, err
	}
	if len(scriptBytes) <= len(codePatched) || !core.EqualBytes(scriptBytes[:len(codePatched)], codePatched) || scriptBytes[len(codePatched)] != 0x6a {
		return nil, errors.New("contracts: locking script is not a spendable META NektarAnchor covenant")
	}
	return decodeAnchorStatePayload(scriptBytes[len(codePatched)+1:])
}

// AnchorLink summarizes one anchor UTXO in a repo's consensus-linearized singleton chain.
type AnchorLink struct {
	TxID           string `json:"txid"`
	OutputIndex    uint32 `json:"outputIndex"`
	N              uint64 `json:"n"`
	Size           uint64 `json:"size"`
	R              string `json:"R"`
	Rp             string `json:"Rp"`
	StateHash      string `json:"stateHash,omitempty"`
	BatchMetaHash  string `json:"batchMetaHash,omitempty"`
	MmrRoot        string `json:"mmrRoot,omitempty"`
	BlockHeaderHex string `json:"blockHeaderHex,omitempty"` // 80-byte (160-hex) BSV block header committing BUMP MerkleRoot
	HeaderTimeUnix int64  `json:"headerTimeUnix,omitempty"` // verified BSV block header timestamp (bytes [68:72])
	AnchorBEEF     []byte `json:"anchorBeef,omitempty"`
}

// CompactProofBundle proves any historical fragment against the shard's HEAD NektarAnchor UTXO
// in O(log N) bytes via an MMR inclusion proof (Leaf -> BatchR -> MMRProof -> HeadAnchor.MmrRoot -> BUMP -> Headers),
// eliminating O(N) ChainTail BEEF transfers for light verifiers.
type CompactProofBundle struct {
	Version        int                     `json:"version"`
	Shard          string                  `json:"shard"`
	BatchN         uint64                  `json:"batchN"`
	BatchSize      uint64                  `json:"batchSize"`
	BatchRoot      string                  `json:"batchRoot"`
	Leaf           string                  `json:"leaf"`
	LeafIndex      int                     `json:"leafIndex"`
	BatchPath      []string                `json:"batchPath"`
	MMRProof       *core.MMRInclusionProof `json:"mmrProof"`
	HeadAnchor     AnchorLink              `json:"headAnchor"`
	HeadAnchorBEEF []byte                  `json:"headAnchorBEEF"`
}

// ProofBundle is the self-contained SPV proof for one memory fragment:
// leaf -> batch Merkle path -> NektarAnchor state -> Atomic BEEF + BUMP -> block headers.
type ProofBundle struct {
	Version    int          `json:"version"`
	Shard      string       `json:"shard"`
	N          uint64       `json:"n"`
	Size       uint64       `json:"size"`
	Leaf       string       `json:"leaf"`
	LeafIndex  int          `json:"leafIndex"`
	Path       []string     `json:"path"`
	Anchor     AnchorLink   `json:"anchor"`
	ChainTail  []AnchorLink `json:"chainTail"`
	AnchorBEEF []byte       `json:"anchorBEEF"`
}

// VerifyResult reports the honest verification outcome for a ProofBundle.
type VerifyResult struct {
	OK               bool   `json:"ok"`
	Settled          bool   `json:"settled"`
	AncestryVerified bool   `json:"ancestryVerified,omitempty"` // true when unmined carried BEEF ancestry passed spv.Verify
	AnchorState      string `json:"anchorState,omitempty"`      // broadcast | mined
	BlockHeight      uint32 `json:"blockHeight,omitempty"`
	HeaderTimeUnix   int64  `json:"headerTimeUnix,omitempty"`
	Depth            int    `json:"depth,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Detail           string `json:"detail,omitempty"`
}

// AnchorBatchMemo caches the verified anchor-tx, ChainTail, and BUMP header result for one (shard, batchN)
// so Recall(VerifySPV:true) and VerifyReceipt avoid re-parsing AnchorBEEF and re-querying headers per fragment.
type AnchorBatchMemo struct {
	State      *AnchorState
	Result     VerifyResult
	AnchorTxID string
}
