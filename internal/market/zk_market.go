package market

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// ErrNoZKAnchor indicates a fragment's anchor predates ZKTree v2 metadata and cannot produce a BlindCapsuleSale proof.
var ErrNoZKAnchor = errors.New("market: fragment anchor missing v2 ZKRoot")

// SetZKEngine attaches a configured *zk.Engine (e.g. with persistent ~/.nektar/zk SRS/key cache) to the market Engine.
func (e *Engine) SetZKEngine(z *zk.Engine) {
	if e == nil {
		return
	}
	e.zkMu.Lock()
	e.zkEng = z
	e.zkMu.Unlock()
}

// HasZKEngine reports whether a *zk.Engine has already been attached or lazily initialized on e.
func (e *Engine) HasZKEngine() bool {
	if e == nil {
		return false
	}
	e.zkMu.Lock()
	ok := e.zkEng != nil
	e.zkMu.Unlock()
	return ok
}

// ZKEngine returns the attached *zk.Engine, lazily initializing one for e's network & NEKTAR_DATA_DIR if needed.
func (e *Engine) ZKEngine() *zk.Engine {
	if e == nil {
		return nil
	}
	e.zkMu.Lock()
	defer e.zkMu.Unlock()
	if e.zkEng != nil {
		return e.zkEng
	}
	netName := "memory"
	if e.mem != nil && e.mem.Chain() != nil {
		netName = e.mem.Chain().Network()
	}
	dataDir := strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR"))
	e.zkEng = zk.NewEngine(zk.EngineConfig{
		DataDir: dataDir,
		Network: netName,
		SRS: zk.SRSConfig{
			DataDir:        dataDir,
			Network:        netName,
			AllowSynthetic: netName != "main" && netName != "mainnet",
		},
	})
	return e.zkEng
}

// shouldUseZKForQuote determines whether the seller should attach a Gear 1 BlindCapsuleSale ZK proof to this quote.
func (e *Engine) shouldUseZKForQuote(want bstack.WantAd, fj *FastMarketJournal) bool {
	if want.RequireZK || want.ZKOnChain {
		return true
	}
	if fj != nil {
		return false
	}
	return e.policy != nil && e.policy.AutonomyConfig().RequireZK
}

// BlindSaleOfferArtifacts bundles a V3-signed KeyedSaleOffer and its Gear 1 / Gear 2 ZK attachments.
type BlindSaleOfferArtifacts struct {
	SaleOffer        *contracts.KeyedSaleOffer
	RevealKey        [32]byte
	ChirpURL         string
	ZKScheme         string
	ZKProofCBOR      []byte
	CiphertextMode   string
	ZKAnchorMetaJSON string
	ZKNonce          string
	VerdictOutpoint  string
	VerdictBEEF      []byte
	VerdictTx        *transaction.Transaction
	VerdictVout      uint32
}

type loadedBlindSaleBatch struct {
	rawFrag  store.FragmentRecord
	anchor   store.BatchAnchor
	plain    []byte
	leafMeta poseidon2.LeafMeta
	tree     *poseidon2.Tree
	incProof *poseidon2.InclusionProof
	zkLeaf   fr.Element
}

func (e *Engine) loadAndAuthorizeBlindSaleBatch(
	ctx context.Context,
	target memory.RecalledFragment,
	listing *store.SellListing,
) (*loadedBlindSaleBatch, error) {
	sellerPrincipal := policy.Principal{Type: "Agent", ID: "market-seller", Level: 0}
	if dec, cErr := e.mem.AuthorizeAction(sellerPrincipal, "disclose", policy.Resource{
		Type:  "Fragment",
		ID:    fmt.Sprintf("%s#%d", target.Shard, target.Seq),
		Level: int64(target.Level),
		Shard: target.Shard,
		Class: target.Class,
	}); cErr != nil || !dec.Allow {
		return nil, fmt.Errorf("market: cedar policy denied disclose of %s#%d", target.Shard, target.Seq)
	}
	if listing == nil {
		listing = &store.SellListing{Shard: target.Shard, AllowRaw: true, Active: true}
	}
	if eval := e.mem.EvaluateSellableFragment(ctx, target, listing, false, "", time.Now().Unix()); !eval.Allowed {
		return nil, fmt.Errorf("market: fragment %s#%d blocked from sale (%s)", target.Shard, target.Seq, eval.Reason)
	}
	rawFrag, err := e.mem.DB().GetFragment(target.Shard, target.Seq) //nolint:contextcheck // SQLite read
	if err != nil {
		return nil, fmt.Errorf("market: load fragment %s#%d: %w", target.Shard, target.Seq, err)
	}
	if rawFrag.BatchN < 0 || rawFrag.ZKLeaf == "" {
		return nil, ErrNoZKAnchor
	}
	anchor, err := e.mem.DB().GetAnchor(target.Shard, rawFrag.BatchN) //nolint:contextcheck // SQLite read
	if err != nil || anchor.ZKRoot == "" {
		return nil, ErrNoZKAnchor
	}
	plain := rawFrag.Data
	if len(plain) == 0 && target.Text != "" {
		plain = []byte(target.Text)
	}
	if len(plain) == 0 {
		return nil, errors.New("market: empty fragment plaintext for blind sale")
	}
	leafMeta, recomputedLeaf := e.mem.ComputeFragmentZKLeaf(rawFrag, plain)
	if !strings.EqualFold(poseidon2.FrToHex(recomputedLeaf), rawFrag.ZKLeaf) {
		return nil, errors.New("market: fragment plaintext does not match anchored ZKLeaf")
	}
	zkLeavesHex, err := e.mem.DB().ListBatchZKLeaves(target.Shard, rawFrag.BatchN) //nolint:contextcheck // SQLite read
	if err != nil || len(zkLeavesHex) == 0 {
		return nil, fmt.Errorf("market: load batch ZK leaves (%s batch %d): %w", target.Shard, rawFrag.BatchN, err)
	}
	leaves := make([]fr.Element, len(zkLeavesHex))
	for i, lh := range zkLeavesHex {
		lf, pErr := poseidon2.HexToFr(lh)
		if pErr != nil {
			return nil, fmt.Errorf("market: decode batch ZK leaf %d: %w", i, pErr)
		}
		leaves[i] = lf
	}
	tree, err := poseidon2.BuildTree(leaves)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(poseidon2.FrToHex(tree.Root()), anchor.ZKRoot) {
		return nil, errors.New("market: rebuilt batch ZKTree root mismatches stored anchor.ZKRoot")
	}
	if rawFrag.ZKIndex < 0 || rawFrag.ZKIndex >= len(leaves) {
		return nil, fmt.Errorf("market: invalid fragment ZKIndex %d for batch size %d", rawFrag.ZKIndex, len(leaves))
	}
	incProof, err := tree.Prove(uint64(rawFrag.ZKIndex))
	if err != nil {
		return nil, err
	}
	return &loadedBlindSaleBatch{
		rawFrag: rawFrag, anchor: anchor, plain: plain, leafMeta: leafMeta,
		tree: tree, incProof: incProof, zkLeaf: leaves[rawFrag.ZKIndex],
	}, nil
}

// PrepareBlindSaleWithFragment seals target's ZK-committed plaintext under a fresh BRC-369 scalar using
// Poseidon2-Duplex AEAD, generates a Gear 1 BN254 PLONK BlindCapsuleSale proof, signs OfferDigestV3,
// and stages the ciphertext on CHIRP/bstore if needed.
func (e *Engine) PrepareBlindSaleWithFragment(
	ctx context.Context,
	want bstack.WantAd,
	target memory.RecalledFragment,
	listing *store.SellListing,
	priceSats uint64,
) (*BlindSaleOfferArtifacts, error) {
	if e.keyInitErr != nil {
		return nil, e.keyInitErr
	}
	if e.signer == nil {
		return nil, errors.New("market: sale signer unavailable")
	}
	if e.mem == nil || e.mem.DB() == nil {
		return nil, errors.New("market: memory store unavailable")
	}
	batch, err := e.loadAndAuthorizeBlindSaleBatch(ctx, target, listing)
	if err != nil {
		return nil, err
	}
	anchor, plain, leafMeta, tree, incProof := batch.anchor, batch.plain, batch.leafMeta, batch.tree, batch.incProof

	k, err := keyed.SampleKey(crand.Reader)
	if err != nil {
		return nil, fmt.Errorf("market: sample BRC-369 key: %w", err)
	}
	defer core.Zero32Array(&k)
	salt, err := keyed.SampleSalt(crand.Reader)
	if err != nil {
		return nil, fmt.Errorf("market: sample BRC-369 salt: %w", err)
	}
	var offerNonce [16]byte
	if b, dErr := hex.DecodeString(strings.TrimSpace(want.ZKNonce)); dErr == nil && len(b) == 16 {
		copy(offerNonce[:], b)
	} else if _, rErr := crand.Read(offerNonce[:]); rErr != nil {
		return nil, fmt.Errorf("market: sample zk offer nonce: %w", rErr)
	}
	offerNonceHex := hex.EncodeToString(offerNonce[:])

	sellerPub := e.signer.PubHex()
	proveRes, err := e.ZKEngine().ProveBlindSale(ctx, zk.BlindSaleProveRequest{
		ContentKey:      k,
		Salt4:           salt,
		OfferNonce16:    offerNonce,
		Plaintext:       plain,
		LeafMeta:        leafMeta,
		ZKTreeRoot:      tree.Root(),
		BatchSize:       tree.Size(),
		InclusionProof:  incProof,
		WantID:          want.WantID,
		BuyerPub:        want.Pub,
		SellerPub:       sellerPub,
		PriceSats:       priceSats,
		WantOntologyHex: want.OntologyID,
		RequireOntMatch: strings.TrimSpace(want.OntologyID) != "",
		MinUnits:        want.ZKMinUnits,
		MinGrade:        poseidon2.GradeToUint8(want.MinGrade),
		MinCreatedAt:    0,
	})
	if err != nil {
		return nil, fmt.Errorf("market: BlindCapsuleSale prove failed: %w", err)
	}
	proofCBOR, err := zk.EncodeProofEnvelopeCBOR(proveRes.Envelope)
	if err != nil {
		return nil, fmt.Errorf("market: encode BlindCapsuleSale CBOR: %w", err)
	}
	anchorMetaJSONBytes, err := marshalAnchorZKMeta(anchor)
	if err != nil {
		return nil, err
	}

	// Gear 2 automatic L1 Groth16 escalation when buyer explicitly sets WantAd.ZKOnChain OR price >= ZKOnChainThresholdSats.
	var verdictOutpoint string
	var verdictBEEF []byte
	var verdictTx *transaction.Transaction
	if e.shouldUseGear2OnChain(want, priceSats) {
		vTx, vOp, vBeef, gErr := e.settleGear2VerdictForSale(ctx, want, target, tree, incProof, batch.leafMeta, k)
		if gErr != nil {
			return nil, fmt.Errorf("market: Gear 2 L1 Groth16 verdict settlement failed: %w", gErr)
		}
		verdictTx, verdictOutpoint, verdictBEEF = vTx, vOp, vBeef
	}

	expiresAt := uint64(time.Now().Add(time.Hour).Unix())
	saleOffer, err := contracts.CreateKeyedSaleOfferV3WithSigner(
		sellerPub, e.signer.SignDigest, nil,
		priceSats, expiresAt+3600, 150, expiresAt,
		want.Pub, target.Leaf, true,
		contracts.SaleOfferV3Opts{
			Key:                  &k,
			Salt:                 &salt,
			Ciphertext:           proveRes.CiphertextBytes,
			CiphertextMode:       proveRes.CiphertextMode,
			ZKProofCommit:        proveRes.Envelope.CommitHex,
			VerdictOutpoint:      verdictOutpoint,
			ExpectedPlainRootHex: poseidon2.FrToHex(leafMeta.PayloadHash),
		},
	)
	if err != nil {
		return nil, err
	}
	e.persistZKProofAudit(proveRes.Envelope, anchor.TxID, verdictTx)
	chirpURL, err := e.stageSaleCiphertextBytes(target.Shard, target.Seq, proveRes.CiphertextBytes, saleOffer)
	if err != nil {
		return nil, err
	}
	revealKey := saleOffer.ContentKey()
	saleOffer.ClearContentKey()
	return &BlindSaleOfferArtifacts{
		SaleOffer:        saleOffer,
		RevealKey:        revealKey,
		ChirpURL:         chirpURL,
		ZKScheme:         proveRes.Envelope.Scheme,
		ZKProofCBOR:      proofCBOR,
		CiphertextMode:   proveRes.CiphertextMode,
		ZKAnchorMetaJSON: string(anchorMetaJSONBytes),
		ZKNonce:          offerNonceHex,
		VerdictOutpoint:  verdictOutpoint,
		VerdictBEEF:      verdictBEEF,
		VerdictTx:        verdictTx,
		VerdictVout:      0,
	}, nil
}

func marshalAnchorZKMeta(anchor store.BatchAnchor) ([]byte, error) {
	var anchorMeta store.BatchAnchorZKMeta
	if len(anchor.BatchMetaJSON) > 0 {
		_ = json.Unmarshal(anchor.BatchMetaJSON, &anchorMeta)
	}
	anchorMeta.Version = 2
	anchorMeta.ZKRoot = anchor.ZKRoot
	anchorMeta.RootHex = anchor.RootHex
	anchorMeta.StateHash = anchor.StateHash
	anchorMeta.AnchorTxID = anchor.TxID
	anchorMeta.BatchSize = anchor.Size
	return json.Marshal(anchorMeta)
}

func (e *Engine) persistZKProofAudit(env *zk.ProofEnvelope, anchorTxID string, verdictTx *transaction.Transaction) {
	pubJSON, err := json.Marshal(env.PublicInputsHex)
	if err != nil {
		return
	}
	verdictTxID := ""
	if verdictTx != nil {
		verdictTxID = verdictTx.TxID().String()
	}
	if err := e.mem.DB().SaveZKProof(store.ZKProofRecord{
		CommitHex:        env.CommitHex,
		CircuitID:        env.CircuitID,
		Scheme:           env.Scheme,
		ProofBytes:       env.ProofBytes,
		PublicInputsJSON: pubJSON,
		AnchorCommitTxID: anchorTxID,
		VerdictTxID:      verdictTxID,
		CreatedAt:        time.Now().Unix(),
	}); err != nil {
		log.Printf("market/zk: persist proof audit %s: %v", env.CommitHex, err)
	}
}

func (e *Engine) stageSaleCiphertextBytes(shard string, seq int64, ctBytes []byte, offer *contracts.KeyedSaleOffer) (string, error) {
	fj := e.FastJournal()
	br := e.getBroker()
	isNATSeller := br != nil && br.PublicURL() == ""
	if fj != nil && !isNATSeller && len(offer.CiphertextHex) > 0 && len(offer.CiphertextHex) <= bstack.InlineOfferMaxHexLen {
		return "", nil
	}
	var chirpURL string
	var hashes [][32]byte
	var err error
	if bstack.ClassifyDeliveryTier(len(ctBytes)) == bstack.DeliveryTierBstore {
		chirpURL, _, _, hashes, err = bstack.BuildBstoreEntryForData(
			e.mem.Objects(),
			"nektar",
			e.signer.PubCompressed(),
			fmt.Sprintf("sales/%s/%d.zk.enc", shard, seq),
			"application/vnd.nektar.zk+poseidon2",
			ctBytes,
			uint64(time.Now().UnixMilli()),
		)
	} else {
		chirpURL, _, hashes, err = bstack.StoreChirpWithHashes(e.mem.Objects(), ctBytes)
	}
	if err != nil {
		return "", err
	}
	if len(hashes) > 0 {
		e.mem.AllowPublicChirpHashes(hashes...)
	}
	if len(offer.CiphertextHex) > bstack.InlineOfferMaxHexLen {
		offer.CiphertextHex = ""
	}
	return chirpURL, nil
}

func extractOfferZKCommitment(
	off bstack.OfferAd,
	so *contracts.KeyedSaleOffer,
	env *zk.ProofEnvelope,
	salt4 [4]byte,
	offerNonce16 [16]byte,
) (byteLen, numChunks uint32, ctCommitHex string, err error) {
	if so.CiphertextHex == "" {
		// Ciphertext was CHIRP-offloaded; extract committed length/chunkCount & ctCommit from proof public inputs
		// (and re-verify against fetched CHIRP ciphertext bytes in verifySaleDelivery before decrypt!).
		if len(env.PublicInputsHex) < 7 {
			return 0, 0, "", errors.New("market: ZK proof envelope truncated public inputs")
		}
		lenFr, lErr := poseidon2.HexToFr(env.PublicInputsHex[5])
		if lErr != nil {
			return 0, 0, "", errors.New("market: invalid ZK proof length public input")
		}
		if off.CiphertextMode == aead.CiphertextModeCompact {
			byteLen = uint32(lenFr.Uint64())
		} else {
			numChunks = uint32(lenFr.Uint64())
		}
		return byteLen, numChunks, env.PublicInputsHex[6], nil
	}
	ctRaw, dErr := hex.DecodeString(so.CiphertextHex)
	if dErr != nil {
		return 0, 0, "", errors.New("market: invalid inline ciphertextHex in ZK offer")
	}
	if so.CiphertextSHA256 != "" && !strings.EqualFold(hex.EncodeToString(core.SHA256(ctRaw)), so.CiphertextSHA256) {
		return 0, 0, "", errors.New("market: inline ciphertextHex SHA-256 mismatch")
	}
	switch off.CiphertextMode {
	case aead.CiphertextModeCompact:
		cc, uErr := aead.UnmarshalCompactCiphertext(ctRaw)
		if uErr != nil {
			return 0, 0, "", fmt.Errorf("market: decode compact ZK ciphertext: %w", uErr)
		}
		if cc.Salt4 != salt4 || cc.OfferNonce16 != offerNonce16 {
			return 0, 0, "", errors.New("market: compact ZK ciphertext nonce/salt mismatch")
		}
		return cc.ByteLen, 0, poseidon2.FrToHex(cc.Commit), nil
	case aead.CiphertextModeVolumetric:
		vc, uErr := aead.UnmarshalVolumetricCiphertext(ctRaw)
		if uErr != nil {
			return 0, 0, "", fmt.Errorf("market: decode volumetric ZK ciphertext: %w", uErr)
		}
		if vc.Salt4 != salt4 || vc.OfferNonce16 != offerNonce16 {
			return 0, 0, "", errors.New("market: volumetric ZK ciphertext nonce/salt mismatch")
		}
		return 0, vc.NumChunks, poseidon2.FrToHex(vc.CipherChunkRoot), nil
	default:
		return 0, 0, "", fmt.Errorf("market: unsupported ZK ciphertextMode %q", off.CiphertextMode)
	}
}

type decodedZKSaleOffer struct {
	saleOffer  *contracts.KeyedSaleOffer
	env        *zk.ProofEnvelope
	anchorMeta store.BatchAnchorZKMeta
	buyerPub   string
}

func decodeAndValidateZKSaleOffer(want bstack.WantAd, off bstack.OfferAd) (*decodedZKSaleOffer, error) {
	if len(off.SaleOffer) == 0 {
		return nil, errors.New("market: ZK offer missing signed V3 SaleOffer")
	}
	var so contracts.KeyedSaleOffer
	if err := json.Unmarshal(off.SaleOffer, &so); err != nil {
		return nil, fmt.Errorf("market: decode ZK saleOffer: %w", err)
	}
	buyerPub := want.Pub
	if buyerPub == "" {
		buyerPub = off.BuyerPub
	}
	if so.Version < 3 {
		return nil, errors.New("market: ZK offer must carry V3-signed OfferDigestV3 SaleOffer")
	}
	if err := contracts.VerifySaleOffer(&so, buyerPub, off.Leaf); err != nil {
		return nil, fmt.Errorf("market: invalid V3 saleOffer signature: %w", err)
	}
	env, err := zk.DecodeProofEnvelopeCBOR(off.ZKProofCBOR)
	if err != nil {
		return nil, fmt.Errorf("market: decode ZK proof CBOR: %w", err)
	}
	if !strings.EqualFold(env.CommitHex, so.ZKProofCommit) {
		return nil, errors.New("market: ZK proof commitHex does not match signed V3 SaleOffer.zkProofCommit")
	}
	if so.CiphertextMode != off.CiphertextMode {
		return nil, errors.New("market: OfferAd ciphertextMode does not match signed V3 SaleOffer.ciphertextMode")
	}
	if off.ZKAnchorMetaJSON == "" {
		return nil, errors.New("market: ZK offer missing zkAnchorMetaJson")
	}
	var anchorMeta store.BatchAnchorZKMeta
	if err := json.Unmarshal([]byte(off.ZKAnchorMetaJSON), &anchorMeta); err != nil {
		return nil, fmt.Errorf("market: decode zkAnchorMetaJson: %w", err)
	}
	if err := zk.VerifyAnchorMetaV2(anchorMeta, anchorMeta.RootHex, anchorMeta.StateHash); err != nil {
		return nil, fmt.Errorf("market: ZK anchor meta verification failed: %w", err)
	}
	if anchorMeta.BatchSize <= 0 {
		return nil, errors.New("market: ZK anchor meta missing positive batchSize")
	}
	return &decodedZKSaleOffer{saleOffer: &so, env: env, anchorMeta: anchorMeta, buyerPub: buyerPub}, nil
}

// VerifyOfferBlindSaleZK verifies an OfferAd's attached Gear 1 BlindCapsuleSale ZK proof BEFORE funding 1 sat.
// Returns (true, nil) if a valid ZK proof is verified, (false, nil) if the offer is a legacy non-ZK offer and
// ZK is not required, or (false, err) if ZK is required or an attached ZK proof is invalid/forged.
func (e *Engine) VerifyOfferBlindSaleZK(ctx context.Context, want bstack.WantAd, off bstack.OfferAd) (bool, error) {
	requireZK := want.RequireZK || (e != nil && e.policy != nil && e.policy.AutonomyConfig().RequireZK)
	if len(off.ZKProofCBOR) == 0 {
		if requireZK {
			return false, errors.New("market: offer missing required BlindCapsuleSale ZK proof")
		}
		return false, nil
	}
	dec, err := decodeAndValidateZKSaleOffer(want, off)
	if err != nil {
		return false, err
	}
	so, env, anchorMeta, buyerPub := dec.saleOffer, dec.env, dec.anchorMeta, dec.buyerPub
	saltBytes, err := hex.DecodeString(so.SaltHex)
	if err != nil || len(saltBytes) != 4 {
		return false, errors.New("market: invalid saltHex in ZK offer")
	}
	var salt4 [4]byte
	copy(salt4[:], saltBytes)

	nonceBytes, err := hex.DecodeString(strings.TrimSpace(off.ZKNonce))
	if err != nil || len(nonceBytes) != 16 {
		return false, errors.New("market: ZK offer missing valid 16-byte zkNonce")
	}
	if strings.TrimSpace(want.ZKNonce) != "" && !strings.EqualFold(strings.TrimSpace(want.ZKNonce), strings.TrimSpace(off.ZKNonce)) {
		return false, errors.New("market: ZK offer zkNonce does not match buyer WantAd challenge")
	}
	var offerNonce16 [16]byte
	copy(offerNonce16[:], nonceBytes)

	byteLen, numChunks, ctCommitHex, err := extractOfferZKCommitment(off, so, env, salt4, offerNonce16)
	if err != nil {
		return false, err
	}
	offerBind := poseidon2.HashOfferBind(want.WantID, buyerPub, off.Pub, offerNonce16, off.PriceSats)
	expPub := zk.BlindSaleExpectedPublic{
		HWrappedHex:      so.Config.HWrapped,
		ZKRootHex:        anchorMeta.ZKRoot,
		BatchSize:        uint64(anchorMeta.BatchSize),
		Salt4:            salt4,
		OfferNonce16:     offerNonce16,
		ByteLen:          byteLen,
		CiphertextCommit: ctCommitHex,
		NumChunks:        numChunks,
		WantOntologyHex:  want.OntologyID,
		RequireOntMatch:  strings.TrimSpace(want.OntologyID) != "",
		MinUnits:         want.ZKMinUnits,
		MinGrade:         poseidon2.GradeToUint8(want.MinGrade),
		MinCreatedAt:     0,
		OfferBindHashHex: poseidon2.FrToHex(offerBind),
	}
	if err := e.ZKEngine().VerifyBlindSale(ctx, env, expPub); err != nil {
		return false, fmt.Errorf("market: BlindCapsuleSale PLONK verification failed: %w", err)
	}
	// Gear 2 L1 Groth16 provenance & statement-binding verification (closes zk/unpinned-vk-or-stage + zk/statement-binding-gap).
	needGear2 := e.shouldUseGear2OnChain(want, off.PriceSats) || strings.TrimSpace(off.VerdictOutpoint) != "" || strings.TrimSpace(so.VerdictOutpoint) != ""
	if needGear2 {
		if strings.TrimSpace(off.VerdictOutpoint) == "" || len(off.VerdictBEEF) == 0 {
			return false, errors.New("market: Gear 2 L1 settlement required but offer is missing verdictOutpoint or verdictBeef")
		}
		if !strings.EqualFold(strings.TrimSpace(off.VerdictOutpoint), strings.TrimSpace(so.VerdictOutpoint)) {
			return false, errors.New("market: OfferAd verdictOutpoint does not match signed V3 SaleOffer.verdictOutpoint")
		}
		if err := e.verifyGear2OfferVerdict(ctx, want, off, so, anchorMeta); err != nil {
			return false, fmt.Errorf("market: Gear 2 ClaimVerdict provenance verification failed: %w", err)
		}
	}
	return true, nil
}

func (e *Engine) verifyGear2OfferVerdict(
	ctx context.Context,
	want bstack.WantAd,
	off bstack.OfferAd,
	so *contracts.KeyedSaleOffer,
	anchorMeta store.BatchAnchorZKMeta,
) error {
	parts := strings.Split(strings.TrimSpace(off.VerdictOutpoint), ":")
	if len(parts) != 2 {
		return errors.New("verdictOutpoint must be <txid>:<vout>")
	}
	wantTxID, err := chainhash.NewHashFromHex(parts[0])
	if err != nil {
		return fmt.Errorf("invalid verdictOutpoint txid: %w", err)
	}
	voutU64, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return fmt.Errorf("invalid verdictOutpoint vout: %w", err)
	}
	_, settleTx, _, err := guard.ParseBEEF(off.VerdictBEEF, guard.DefaultBound)
	if err != nil || settleTx == nil {
		return fmt.Errorf("parse verdictBeef: %w", err)
	}
	if !settleTx.TxID().IsEqual(wantTxID) {
		return errors.New("verdictBeef txid does not match verdictOutpoint")
	}
	hwBytes, err := hex.DecodeString(so.Config.HWrapped)
	if err != nil || len(hwBytes) != 32 {
		return errors.New("invalid saleOffer hWrapped")
	}
	zkRootBytes, err := hex.DecodeString(anchorMeta.ZKRoot)
	if err != nil || len(zkRootBytes) != 32 {
		return errors.New("invalid anchorMeta zkRoot")
	}
	sellerPKH, err := hex.DecodeString(so.Config.SellerPKH)
	if err != nil || len(sellerPKH) != 20 {
		return errors.New("invalid saleOffer sellerPkh")
	}
	var hw32, zkRoot32 [32]byte
	copy(hw32[:], hwBytes)
	copy(zkRoot32[:], zkRootBytes)
	expectedQueryID := sha256.Sum256([]byte("nektar:gear2:want:" + want.WantID))

	netName := "testnet"
	if e != nil && e.mem != nil && e.mem.Chain() != nil {
		netName = e.mem.Chain().Network()
	}
	vState, err := contracts.VerifyNektarGrothClaimVerdictTxForNetwork(
		ctx,
		netName,
		settleTx,
		uint32(voutU64),
		hw32,
		zkRoot32,
		uint64(anchorMeta.BatchSize),
		expectedQueryID[:],
		sellerPKH,
	)
	if err != nil {
		return err
	}
	if offLeafBytes, lErr := hex.DecodeString(strings.TrimSpace(off.Leaf)); lErr == nil && len(offLeafBytes) == 32 {
		if !bytes.Equal(vState.ReceiptHash, offLeafBytes) {
			return errors.New("ClaimVerdict receiptHash does not match OfferAd fragment leaf")
		}
	}
	return nil
}

// filterAndVerifyCandidateOffersZK verifies attached BlindCapsuleSale ZK proofs on every candidate offer
// before ranking or funding 1 sat, returning eligible offers and the set of ZK-verified offerIDs.
func (e *Engine) filterAndVerifyCandidateOffersZK(ctx context.Context, want bstack.WantAd, offers []bstack.OfferAd) ([]bstack.OfferAd, map[string]bool) {
	verifiedZK := make(map[string]bool)
	out := make([]bstack.OfferAd, 0, len(offers))
	for _, off := range offers {
		ok, err := e.VerifyOfferBlindSaleZK(ctx, want, off)
		if err != nil {
			log.Printf("market: rejected offer %s (seller=%s) on pre-payment ZK check: %v", off.OfferID, off.Pub, err)
			continue
		}
		if ok {
			verifiedZK[off.OfferID] = true
		}
		out = append(out, off)
	}
	return out, verifiedZK
}

// verifyDeliveryZKBindings cross-checks at delivery time that:
//  1. If ciphertext was CHIRP-offloaded, its Poseidon2 commitment matches the pre-verified ZK proof's CiphertextCommit.
//  2. If a ProofBundle is present, its SPV-verified NektarAnchor.StateHash & TxID match the pre-pay ZKAnchorMetaJSON.
func verifyDeliveryZKBindings(chosen bstack.OfferAd, saleOffer *contracts.KeyedSaleOffer, proofBundle *contracts.ProofBundle) string {
	if len(chosen.ZKProofCBOR) == 0 {
		return ""
	}
	env, err := zk.DecodeProofEnvelopeCBOR(chosen.ZKProofCBOR)
	if err != nil || len(env.PublicInputsHex) < 7 {
		return "ZK delivery binding check failed: invalid ZKProofCBOR"
	}
	// 1. Verify ciphertext bytes match ZK-committed CiphertextCommit / CipherChunkRoot.
	if saleOffer.CiphertextHex != "" {
		ctRaw, dErr := hex.DecodeString(saleOffer.CiphertextHex)
		if dErr != nil {
			return "ZK delivery binding check failed: invalid ciphertextHex"
		}
		var gotCommit string
		switch saleOffer.CiphertextMode {
		case aead.CiphertextModeCompact:
			cc, uErr := aead.UnmarshalCompactCiphertext(ctRaw)
			if uErr != nil {
				return "ZK delivery binding check failed: " + uErr.Error()
			}
			gotCommit = poseidon2.FrToHex(cc.Commit)
		case aead.CiphertextModeVolumetric:
			vc, uErr := aead.UnmarshalVolumetricCiphertext(ctRaw)
			if uErr != nil {
				return "ZK delivery binding check failed: " + uErr.Error()
			}
			gotCommit = poseidon2.FrToHex(vc.CipherChunkRoot)
		}
		if gotCommit != "" && !strings.EqualFold(gotCommit, env.PublicInputsHex[6]) {
			return "ZK delivery binding check failed: delivered ciphertext does not match ZK-verified ciphertext commitment"
		}
	}
	// 2. Cross-check ProofBundle anchor matches ZKAnchorMetaJSON (prevents anchor substitution).
	if proofBundle != nil && chosen.ZKAnchorMetaJSON != "" {
		var anchorMeta store.BatchAnchorZKMeta
		if uErr := json.Unmarshal([]byte(chosen.ZKAnchorMetaJSON), &anchorMeta); uErr != nil {
			return "ZK delivery binding check failed: corrupt zkAnchorMetaJson"
		}
		if anchorMeta.StateHash != "" && proofBundle.Anchor.StateHash != "" &&
			!strings.EqualFold(anchorMeta.StateHash, proofBundle.Anchor.StateHash) {
			return "ZK delivery binding check failed: ProofBundle StateHash mismatches ZK-committed anchor StateHash"
		}
		if anchorMeta.AnchorTxID != "" && proofBundle.Anchor.TxID != "" &&
			!strings.EqualFold(anchorMeta.AnchorTxID, proofBundle.Anchor.TxID) {
			return "ZK delivery binding check failed: ProofBundle AnchorTxID mismatches ZK-committed AnchorTxID"
		}
	}
	return ""
}

func (e *Engine) shouldUseGear2OnChain(want bstack.WantAd, priceSats uint64) bool {
	if want.ZKOnChain {
		return true
	}
	if e != nil && e.policy != nil {
		thresh := e.policy.AutonomyConfig().ZKOnChainThresholdSats
		if thresh > 0 && priceSats >= thresh {
			return true
		}
	}
	return false
}

// settleGear2VerdictForSale generates an OnChainVerdict Groth16 proof, locks + settles NektarGrothClaim.SettleValid
// on BSV L1 (verified through the real BSV Chronicle VM), and returns the emitted ClaimVerdict UTXO for BuyGated co-spend.
//
//nolint:revive // internal Gear 2 settlement helper
func (e *Engine) settleGear2VerdictForSale(
	ctx context.Context,
	want bstack.WantAd,
	_ memory.RecalledFragment,
	tree *poseidon2.Tree,
	incProof *poseidon2.InclusionProof,
	leafMeta poseidon2.LeafMeta,
	contentKey [32]byte,
) (*transaction.Transaction, string, []byte, error) {
	if e.mem == nil || e.mem.Chain() == nil {
		return nil, "", nil, errors.New("market: chain port unavailable for Gear 2 settlement")
	}
	sellerPKH := core.Hash160(e.signer.PubCompressed())
	depositorPKH, err := e.mem.Chain().FundPKH(ctx)
	if err != nil || len(depositorPKH) != 20 {
		depositorPKH = sellerPKH
	}
	hWrapped := keyed.Commitment(contentKey)
	rcptHash := leafMeta.SHALeaf
	qID := sha256.Sum256([]byte("nektar:gear2:want:" + want.WantID))

	stmtHash, err := circuits.ComputeVerdictStatementHash(rcptHash, hWrapped, qID, sellerPKH)
	if err != nil {
		return nil, "", nil, err
	}
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	rLo, rHi, _ := poseidon2.Bytes32ToLimbs(rcptHash[:])
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qID[:])
	pkhFr, _ := poseidon2.Bytes20ToFr(sellerPKH)
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(leafMeta.OntologyID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(leafMeta.EdgesRoot[:])
	distilled := 0
	if leafMeta.Distilled {
		distilled = 1
	}

	w := &circuits.OnChainVerdictCircuit{
		StatementHash: stmtHash,
		HWrappedLo:    hwLo,
		HWrappedHi:    hwHi,
		ZKRoot:        tree.Root(),
		BatchSize:     tree.Size(),
		ReceiptHashLo: rLo,
		ReceiptHashHi: rHi,
		QueryIdLo:     qLo,
		QueryIdHi:     qHi,
		SellerPkhFr:   pkhFr,
		PayloadHash:   leafMeta.PayloadHash,
		OntLo:         ontLo,
		OntHi:         ontHi,
		EdgesLo:       edgLo,
		EdgesHi:       edgHi,
		UnitCount:     leafMeta.UnitCount,
		Grade:         leafMeta.Grade,
		Level:         leafMeta.Level,
		Distilled:     distilled,
		CreatedAt:     leafMeta.CreatedAt,
		Index:         incProof.Index,
	}
	for i := range 32 {
		w.KeyBytes[i] = uints.NewU8(contentKey[i])
	}
	for i := range poseidon2.TreeDepth {
		w.Siblings[i] = incProof.Siblings[i]
	}

	zkEng := e.ZKEngine()
	vk, err := zkEng.OnChainVerdictVK()
	if err != nil {
		return nil, "", nil, err
	}
	_, grothProof, err := zkEng.ProveOnChainVerdict(ctx, w)
	if err != nil {
		return nil, "", nil, err
	}

	zkRootElem := tree.Root()
	zkRootBytes := zkRootElem.Bytes()
	claimParams := contracts.NektarGrothClaimParams{
		StatementHash: poseidon2.FrToBigInt(stmtHash),
		HWrappedLo:    poseidon2.FrToBigInt(hwLo),
		HWrappedHi:    poseidon2.FrToBigInt(hwHi),
		ZKRoot:        poseidon2.FrToBigInt(zkRootElem),
		BatchSize:     new(big.Int).SetUint64(tree.Size()),
		ReceiptHash:   rcptHash[:],
		JournalRoot:   zkRootBytes[:],
		QueryID:       qID[:],
		PayeePKH:      sellerPKH,
		DepositorPKH:  depositorPKH,
		RefundAfter:   uint64(time.Now().Add(2 * time.Hour).Unix()),
		MaxFee:        5000,
	}
	netName := e.mem.Chain().Network()
	claimLock, err := contracts.EncodeNektarGrothClaimLockingScriptForNetwork(netName, claimParams)
	if err != nil {
		return nil, "", nil, err
	}
	fundTx, _, fee, spend, err := e.mem.Chain().BuildFundedTxWithMeta(ctx, []*transaction.TransactionOutput{{
		Satoshis:      4000,
		LockingScript: claimLock,
	}}, "gear2-groth16-claim", []string{"zk", "gear2"})
	if err != nil {
		return nil, "", nil, fmt.Errorf("fund NektarGrothClaim UTXO: %w", err)
	}
	if _, err := e.mem.Chain().Broadcast(ctx, fundTx, fee, spend); err != nil {
		return nil, "", nil, fmt.Errorf("broadcast NektarGrothClaim UTXO: %w", err)
	}
	settleTx, err := contracts.BuildNektarGrothClaimSettleValidTxForNetwork(netName, fundTx, 0, claimParams, vk, grothProof, 1, 1500)
	if err != nil {
		return nil, "", nil, err
	}
	if _, err := e.mem.Chain().SubmitCovenantTx(ctx, settleTx); err != nil {
		if e.mem.DB() != nil {
			if fundBEEF, bErr := chain.SafeAtomicBEEF(fundTx); bErr == nil {
				fundTxID := fundTx.TxID().String()
				raw, _ := json.Marshal(EscrowObligationPayload{
					EscrowTxID:  fundTxID,
					EscrowVout:  0,
					EscrowBEEF:  hex.EncodeToString(fundBEEF),
					RefundAfter: claimParams.RefundAfter,
					MaxFee:      claimParams.MaxFee,
					GrothClaim: &GrothClaimObligationSpec{
						StatementHashHex: hex.EncodeToString(claimParams.StatementHash.Bytes()),
						HWrappedLoHex:    hex.EncodeToString(claimParams.HWrappedLo.Bytes()),
						HWrappedHiHex:    hex.EncodeToString(claimParams.HWrappedHi.Bytes()),
						ZKRootHex:        hex.EncodeToString(claimParams.ZKRoot.Bytes()),
						BatchSize:        tree.Size(),
						ReceiptHashHex:   hex.EncodeToString(claimParams.ReceiptHash),
						JournalRootHex:   hex.EncodeToString(claimParams.JournalRoot),
						QueryIDHex:       hex.EncodeToString(claimParams.QueryID),
						PayeePKH:         hex.EncodeToString(claimParams.PayeePKH),
						DepositorPKH:     hex.EncodeToString(claimParams.DepositorPKH),
						RefundAfter:      claimParams.RefundAfter,
						MaxFee:           claimParams.MaxFee,
					},
				})
				if obErr := e.mem.DB().UpsertObligation(store.ObligationRecord{
					ID:           ObligationID("grothclaim:"+fundTxID, ObligationRefundClaimable),
					DealID:       "grothclaim:" + fundTxID,
					Role:         "seller",
					Kind:         ObligationRefundClaimable,
					AmountSats:   4000,
					TxID:         fundTxID,
					DeadlineUnix: int64(claimParams.RefundAfter),
					Status:       "open",
					LastError:    "SettleValid broadcast failed; eligible for NektarGrothClaim.Refund after RefundAfter",
					PayloadJSON:  raw,
				}); obErr != nil {
					log.Printf("market/zk: record grothclaim refund obligation for %s: %v", fundTxID, obErr)
				}
			}
		}
		return nil, "", nil, fmt.Errorf("submit NektarGrothClaim.SettleValid: %w", err)
	}
	verdictBEEF, _ := chain.SafeAtomicBEEF(settleTx)
	verdictOutpoint := fmt.Sprintf("%s:%d", settleTx.TxID().String(), 0)
	return settleTx, verdictOutpoint, verdictBEEF, nil
}

func validateVerdictBEEFOutput(verdictBEEF []byte, wantTxID *chainhash.Hash, vout uint32, expectedSellerPKH []byte) error {
	_, vtx, _, pErr := guard.ParseBEEF(verdictBEEF, guard.DefaultBound)
	if pErr != nil || vtx == nil {
		return fmt.Errorf("invalid verdictBeef: %w", pErr)
	}
	if !vtx.TxID().IsEqual(wantTxID) {
		return errors.New("verdictBeef txid does not match verdictOutpoint")
	}
	if int(vout) >= len(vtx.Outputs) || vtx.Outputs[vout] == nil || vtx.Outputs[vout].LockingScript == nil {
		return errors.New("verdictBeef missing ClaimVerdict output")
	}
	st, dErr := contracts.DecodeClaimVerdict(*vtx.Outputs[vout].LockingScript)
	if dErr != nil {
		return fmt.Errorf("verdictBeef output is not valid ClaimVerdict: %w", dErr)
	}
	if len(expectedSellerPKH) == 20 && !bytes.Equal(st.PayeePKH, expectedSellerPKH) {
		return errors.New("ClaimVerdict payeePkh does not match sellerPkh")
	}
	return nil
}

// parseVerdictOutpoint parses "<txid>:<vout>" into 36-byte BIP-143 outpoint bytes and, when verdictBEEF is
// attached, verifies that output[vout] is a valid ClaimVerdict paying expectedSellerPKH.
func parseVerdictOutpoint(outpointStr string, verdictBEEF []byte, expectedSellerPKH []byte) ([]byte, error) {
	parts := strings.Split(strings.TrimSpace(outpointStr), ":")
	if len(parts) != 2 {
		return nil, errors.New("verdictOutpoint must be <txid>:<vout>")
	}
	h, err := chainhash.NewHashFromHex(parts[0])
	if err != nil {
		return nil, fmt.Errorf("invalid verdictOutpoint txid: %w", err)
	}
	voutU64, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid verdictOutpoint vout: %w", err)
	}
	vout := uint32(voutU64)
	if len(verdictBEEF) > 0 {
		if err := validateVerdictBEEFOutput(verdictBEEF, h, vout, expectedSellerPKH); err != nil {
			return nil, err
		}
	}
	return contracts.EncodeOutpointBytes(h, vout), nil
}
