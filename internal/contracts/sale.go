package contracts

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/zk/aead"
)

// SaleConfig holds the DisclosureSale Rúnar covenant parameters.
type SaleConfig struct {
	SellerPKH   string `json:"sellerPkh"`
	Price       uint64 `json:"price"`
	HWrapped    string `json:"hWrapped"` // sha256(wrappedKey) — binds escrow to BRC-369 content key!
	RefundAfter uint64 `json:"refundAfter"`
	MaxFee      uint64 `json:"maxFee"`
}

// KeyedSaleOffer pairs a BRC-369 keyed content commitment with a signed DisclosureSale offer.
type KeyedSaleOffer struct {
	Config           SaleConfig `json:"cfg"`
	SellerPub        string     `json:"sellerPub"`
	KeyCommitment    string     `json:"keyCommitment"`              // BRC-369 keyed.Commitment(k)
	SaltHex          string     `json:"saltHex"`                    // BRC-369 4-byte segment salt
	CiphertextHex    string     `json:"ciphertextHex"`              // BRC-369 encrypted payload (may be stripped on wire if CHIRP-offloaded)
	CiphertextSHA256 string     `json:"ciphertextSha256,omitempty"` // SHA-256 of ciphertext (allows signature verification even when CiphertextHex is offloaded to CHIRP)
	ExpiresAt        uint64     `json:"expiresAt,omitempty"`
	OfferSig         string     `json:"offerSig"`
	Artifact         CovenantID `json:"artifact"`
	Direct           bool       `json:"direct,omitempty"`
	Version          int        `json:"version,omitempty"`         // 2 = framed OfferDigestV2, 3 = OfferDigestV3 (+ZK/Gear2 fields)
	PayloadFormat    string     `json:"payloadFormat,omitempty"`   // "nkt" when sealed payload is a self-verifying .nkt capsule
	VerdictOutpoint      string     `json:"verdictOutpoint,omitempty"`      // Gear 2 ClaimVerdict "<txid>:<vout>" (signed in V3)
	ZKProofCommit        string     `json:"zkProofCommit,omitempty"`        // 32-byte hex SHA-256 of canonical ZKProofCBOR (signed in V3)
	CiphertextMode       string     `json:"ciphertextMode,omitempty"`       // ""/"brc369" | "poseidon2-aead-v1" | "poseidon2-chunk-v1" (signed in V3)
	ExpectedPlainRootHex string     `json:"expectedPlainRootHex,omitempty"` // ZK-verified PlainChunkRoot for volumetric fraud detection
	// Seller-only secret material (never placed on public wire offer).
	contentKey [32]byte
}

// ContentKey returns the raw BRC-369 32-byte content scalar for seller-side conditional release.
func (o *KeyedSaleOffer) ContentKey() [32]byte { return o.contentKey }

// ClearContentKey wipes the seller-side secret content key from memory.
func (o *KeyedSaleOffer) ClearContentKey() { core.Zero32Array(&o.contentKey) }

// OfferDigestV2 computes the domain-separated, length-prefixed SHA-256 digest (v2)
// binding every MITM-sensitive offer field unambiguously (F-13).
//
//nolint:revive // exported API signature
func OfferDigestV2(cfg SaleConfig, buyerPub, leafHex string, expiresAt uint64, keyCommit, salt, ctHash []byte) ([]byte, error) {
	sellerPKH, err := hex.DecodeString(cfg.SellerPKH)
	if err != nil {
		return nil, err
	}
	hWrapped, err := hex.DecodeString(cfg.HWrapped)
	if err != nil {
		return nil, err
	}
	var buyerBytes []byte
	if buyerPub != "" {
		buyerBytes, err = hex.DecodeString(buyerPub)
		if err != nil {
			return nil, err
		}
	}
	var leafBytes []byte
	if leafHex != "" {
		leafBytes, err = hex.DecodeString(leafHex)
		if err != nil {
			return nil, err
		}
	}
	return core.DSHA256(core.Concat(
		core.TagSaleOfferV2,
		core.Field(sellerPKH),
		core.Field(hWrapped),
		core.U64LE(cfg.Price),
		core.U64LE(cfg.RefundAfter),
		core.U64LE(cfg.MaxFee),
		core.Field(buyerBytes),
		core.Field(leafBytes),
		core.U64LE(expiresAt),
		core.Field(keyCommit),
		core.Field(salt),
		core.Field(ctHash),
	)), nil
}

// OfferDigestV3 computes the domain-separated, length-prefixed SHA-256 digest (v3)
// signing all V2 fields PLUS VerdictOutpoint, ZKProofCommit, and CiphertextMode so a MITM
// cannot strip Zero-Knowledge proofs or downgrade Gear 2 escrows.
//
//nolint:revive // exported API signature
func OfferDigestV3(
	cfg SaleConfig,
	buyerPub, leafHex string,
	expiresAt uint64,
	keyCommit, salt, ctHash []byte,
	verdictOutpoint, zkProofCommit, ciphertextMode string,
) ([]byte, error) {
	sellerPKH, err := hex.DecodeString(cfg.SellerPKH)
	if err != nil {
		return nil, err
	}
	hWrapped, err := hex.DecodeString(cfg.HWrapped)
	if err != nil {
		return nil, err
	}
	var buyerBytes []byte
	if buyerPub != "" {
		buyerBytes, err = hex.DecodeString(buyerPub)
		if err != nil {
			return nil, err
		}
	}
	var leafBytes []byte
	if leafHex != "" {
		leafBytes, err = hex.DecodeString(leafHex)
		if err != nil {
			return nil, err
		}
	}
	return core.DSHA256(core.Concat(
		core.TagSaleOfferV3,
		core.Field(sellerPKH),
		core.Field(hWrapped),
		core.U64LE(cfg.Price),
		core.U64LE(cfg.RefundAfter),
		core.U64LE(cfg.MaxFee),
		core.Field(buyerBytes),
		core.Field(leafBytes),
		core.U64LE(expiresAt),
		core.Field(keyCommit),
		core.Field(salt),
		core.Field(ctHash),
		core.Field([]byte(verdictOutpoint)),
		core.Field([]byte(zkProofCommit)),
		core.Field([]byte(ciphertextMode)),
	)), nil
}

// SaleOfferV3Opts configures V3 KeyedSaleOffer signing (with optional pre-sealed Poseidon2-AEAD ciphertext and ZK metadata).
type SaleOfferV3Opts struct {
	Key             *[32]byte            // optional pre-sampled 32-byte BRC-369 content scalar
	Salt            *[keyed.SaltLen]byte // optional pre-sampled 4-byte salt
	Ciphertext      []byte               // optional pre-sealed ciphertext matching CiphertextMode
	CiphertextMode       string               // ""/"brc369" | "poseidon2-aead-v1" | "poseidon2-chunk-v1"
	ZKProofCommit        string               // optional 32-byte hex SHA-256 of canonical ZKProofCBOR
	VerdictOutpoint      string               // optional Gear 2 ClaimVerdict "<txid>:<vout>"
	PayloadFormat        string               // e.g. "nkt"
	ExpectedPlainRootHex string               // optional ZK-verified volumetric PlainChunkRoot hex
}

func resolveSaleOfferKeyAndSalt(opts SaleOfferV3Opts) ([32]byte, [keyed.SaltLen]byte, error) {
	var k [32]byte
	var salt [keyed.SaltLen]byte
	var err error
	if opts.Key != nil {
		k = *opts.Key
	} else {
		k, err = keyed.SampleKey(rand.Reader)
		if err != nil {
			return k, salt, fmt.Errorf("sale: sample BRC-369 key: %w", err)
		}
	}
	if opts.Salt != nil {
		salt = *opts.Salt
	} else {
		salt, err = keyed.SampleSalt(rand.Reader)
		if err != nil {
			return k, salt, fmt.Errorf("sale: sample BRC-369 salt: %w", err)
		}
	}
	return k, salt, nil
}

func sealSaleOfferCiphertext(k [32]byte, salt [keyed.SaltLen]byte, ctMode string, plaintext, existing []byte) ([]byte, error) {
	if len(existing) > 0 {
		return existing, nil
	}
	switch ctMode {
	case "", aead.CiphertextModeBRC369:
		return keyed.SealSegment(k, salt, plaintext)
	case aead.CiphertextModeCompact:
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, err
		}
		sc, err := aead.SealCompact(k, salt, nonce, plaintext)
		if err != nil {
			return nil, err
		}
		return sc.MarshalBinary(), nil
	case aead.CiphertextModeVolumetric:
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, err
		}
		sv, err := aead.SealVolumetric(k, salt, nonce, plaintext)
		if err != nil {
			return nil, err
		}
		return sv.MarshalBinary(), nil
	default:
		return nil, fmt.Errorf("sale: unsupported ciphertextMode %q", ctMode)
	}
}

// CreateKeyedSaleOfferV3WithSigner creates a V3-signed KeyedSaleOffer binding ZKProofCommit, CiphertextMode,
// and VerdictOutpoint under TagSaleOfferV3.
//
//nolint:revive // exported API signature
func CreateKeyedSaleOfferV3WithSigner(
	sellerPubHex string,
	signDigest func([]byte) ([]byte, error),
	plaintext []byte,
	price, refundAfter, maxFee, expiresAt uint64,
	buyerPub, leafHex string,
	direct bool,
	opts SaleOfferV3Opts,
) (*KeyedSaleOffer, error) {
	if signDigest == nil {
		return nil, errors.New("sale: signDigest is nil")
	}
	_, sellerPubBytes, err := core.ParseStrictCompressedPubKey(sellerPubHex)
	if err != nil {
		return nil, fmt.Errorf("sale: invalid sellerPub: %w", err)
	}
	k, salt, err := resolveSaleOfferKeyAndSalt(opts)
	if err != nil {
		return nil, err
	}
	ctMode := opts.CiphertextMode
	ct, err := sealSaleOfferCiphertext(k, salt, ctMode, plaintext, opts.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("sale: seal segment (%s): %w", ctMode, err)
	}
	commit := keyed.Commitment(k)
	sellerPKH := hex.EncodeToString(core.Hash160(sellerPubBytes))
	cfg := SaleConfig{
		SellerPKH:   sellerPKH,
		Price:       price,
		HWrapped:    hex.EncodeToString(commit[:]),
		RefundAfter: refundAfter,
		MaxFee:      maxFee,
	}
	ctHash := core.SHA256(ct)
	digest, err := OfferDigestV3(cfg, buyerPub, leafHex, expiresAt, commit[:], salt[:], ctHash, opts.VerdictOutpoint, opts.ZKProofCommit, ctMode)
	if err != nil {
		return nil, err
	}
	sigDER, err := signDigest(digest)
	if err != nil {
		return nil, fmt.Errorf("sale: sign v3 offer: %w", err)
	}
	art, err := LoadArtifact("DisclosureSale")
	if err != nil {
		return nil, err
	}
	return &KeyedSaleOffer{
		Config:           cfg,
		SellerPub:        hex.EncodeToString(sellerPubBytes),
		KeyCommitment:    hex.EncodeToString(commit[:]),
		SaltHex:          hex.EncodeToString(salt[:]),
		CiphertextHex:    hex.EncodeToString(ct),
		CiphertextSHA256: hex.EncodeToString(ctHash),
		ExpiresAt:        expiresAt,
		OfferSig:         hex.EncodeToString(sigDER),
		Artifact:         art.ID(),
		Direct:           direct,
		Version:          3,
		PayloadFormat:    opts.PayloadFormat,
		VerdictOutpoint:      opts.VerdictOutpoint,
		ZKProofCommit:        opts.ZKProofCommit,
		CiphertextMode:       ctMode,
		ExpectedPlainRootHex: opts.ExpectedPlainRootHex,
		contentKey:           k,
	}, nil
}

// CreateKeyedSaleOffer seals plaintext under a fresh BRC-369 content key (lightwebinc/bcommon/keyed),
// commits keyed.Commitment(k) into DisclosureSale's hWrapped, and signs the offer with sellerKey (v2 framed digest).
//
//nolint:revive // exported API signature
func CreateKeyedSaleOffer(
	sellerKey *ec.PrivateKey,
	plaintext []byte,
	price, refundAfter, maxFee, expiresAt uint64,
	buyerPub, leafHex string,
	direct bool,
) (*KeyedSaleOffer, error) {
	if sellerKey == nil {
		return nil, errors.New("sale: sellerKey is nil")
	}
	pubHex := hex.EncodeToString(sellerKey.PubKey().Compressed())
	return CreateKeyedSaleOfferWithSigner(
		pubHex,
		func(digest []byte) ([]byte, error) {
			sig, err := sellerKey.Sign(digest)
			if err != nil {
				return nil, err
			}
			return sig.Serialize(), nil
		},
		plaintext, price, refundAfter, maxFee, expiresAt, buyerPub, leafHex, direct,
	)
}

// CreateKeyedSaleOfferWithSigner seals plaintext under a fresh BRC-369 content key and signs the
// DisclosureSale offer via an abstract digest signer so callers outside internal/wallet never hold *ec.PrivateKey.
//
//nolint:revive // exported API signature
func CreateKeyedSaleOfferWithSigner(
	sellerPubHex string,
	signDigest func([]byte) ([]byte, error),
	plaintext []byte,
	price, refundAfter, maxFee, expiresAt uint64,
	buyerPub, leafHex string,
	direct bool,
) (*KeyedSaleOffer, error) {
	if signDigest == nil {
		return nil, errors.New("sale: signDigest is nil")
	}
	_, sellerPubBytes, err := core.ParseStrictCompressedPubKey(sellerPubHex)
	if err != nil {
		return nil, fmt.Errorf("sale: invalid sellerPub: %w", err)
	}
	k, err := keyed.SampleKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("sale: sample BRC-369 key: %w", err)
	}
	salt, err := keyed.SampleSalt(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("sale: sample BRC-369 salt: %w", err)
	}
	ct, err := keyed.SealSegment(k, salt, plaintext)
	if err != nil {
		return nil, fmt.Errorf("sale: seal segment: %w", err)
	}
	commit := keyed.Commitment(k)
	// F-05 native BRC-369 fair exchange: DisclosureSale verifies sha256("metanet keyed content commitment v1" || wrapped) === hWrapped
	// directly under Bitcoin Script consensus, so hWrapped MUST equal keyed.Commitment(k) (KeyCommitment).
	hWrapped := commit[:]

	sellerPKH := hex.EncodeToString(core.Hash160(sellerPubBytes))
	cfg := SaleConfig{
		SellerPKH:   sellerPKH,
		Price:       price,
		HWrapped:    hex.EncodeToString(hWrapped),
		RefundAfter: refundAfter,
		MaxFee:      maxFee,
	}
	ctHash := core.SHA256(ct)
	digest, err := OfferDigestV2(cfg, buyerPub, leafHex, expiresAt, commit[:], salt[:], ctHash)
	if err != nil {
		return nil, err
	}
	sigDER, err := signDigest(digest)
	if err != nil {
		return nil, fmt.Errorf("sale: sign offer: %w", err)
	}
	art, err := LoadArtifact("DisclosureSale")
	if err != nil {
		return nil, err
	}
	return &KeyedSaleOffer{
		Config:           cfg,
		SellerPub:        hex.EncodeToString(sellerPubBytes),
		KeyCommitment:    hex.EncodeToString(commit[:]),
		SaltHex:          hex.EncodeToString(salt[:]),
		CiphertextHex:    hex.EncodeToString(ct),
		CiphertextSHA256: hex.EncodeToString(ctHash),
		ExpiresAt:        expiresAt,
		OfferSig:         hex.EncodeToString(sigDER),
		Artifact:         art.ID(),
		Direct:           direct,
		Version:          2,
		contentKey:       k,
	}, nil
}

func resolveOfferCiphertextHash(offer *KeyedSaleOffer) ([]byte, error) {
	switch {
	case offer.CiphertextHex != "":
		ctBytes, err := hex.DecodeString(offer.CiphertextHex)
		if err != nil {
			return nil, errors.New("sale: invalid ciphertextHex")
		}
		ctHash := core.SHA256(ctBytes)
		if offer.CiphertextSHA256 != "" && offer.CiphertextSHA256 != hex.EncodeToString(ctHash) {
			return nil, errors.New("sale: ciphertextHex does not match ciphertextSha256")
		}
		return ctHash, nil
	case offer.CiphertextSHA256 != "":
		// Offloaded >4KB CHIRP ciphertext: verify signature over committed ciphertextSha256.
		ctHash, err := hex.DecodeString(offer.CiphertextSHA256)
		if err != nil || len(ctHash) != 32 {
			return nil, errors.New("sale: invalid ciphertextSha256")
		}
		return ctHash, nil
	default:
		return nil, errors.New("sale: offer must include ciphertextHex or ciphertextSha256")
	}
}

func verifySaleOfferFields(offer *KeyedSaleOffer, buyerPub, leafHex string) (commitBytes, saltBytes, ctHash []byte, err error) {
	if offer.ExpiresAt == 0 || int64(offer.ExpiresAt) < time.Now().Unix() {
		return nil, nil, nil, errors.New("sale: offer missing expiry or expired")
	}
	art, err := LoadArtifact("DisclosureSale")
	if err != nil {
		return nil, nil, nil, err
	}
	if offer.Artifact.ScriptHash != art.ID().ScriptHash {
		return nil, nil, nil, errors.New("sale: DisclosureSale covenant artifact hash mismatch")
	}
	_, pubBytes, err := core.ParseFastStrictPubKey(offer.SellerPub)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sale: invalid sellerPub: %w", err)
	}
	if len(offer.Config.SellerPKH) != 40 || hex.EncodeToString(core.Hash160(pubBytes[:])) != offer.Config.SellerPKH {
		return nil, nil, nil, errors.New("sale: sellerPkh does not match sellerPub")
	}
	if hwBytes, hwErr := hex.DecodeString(offer.Config.HWrapped); hwErr != nil || len(hwBytes) != 32 {
		return nil, nil, nil, errors.New("sale: hWrapped must be 32-byte hex")
	}
	// F-05 native BRC-369 fair exchange: on-chain DisclosureSale checks keyed.Commitment(wrapped) === hWrapped,
	// so hWrapped MUST equal KeyCommitment before any buyer funds the escrow.
	if offer.Config.HWrapped != offer.KeyCommitment {
		return nil, nil, nil, errors.New("sale: hWrapped does not match BRC-369 keyCommitment")
	}
	if buyerPub != "" {
		if _, _, bErr := core.ParseFastStrictPubKey(buyerPub); bErr != nil {
			return nil, nil, nil, fmt.Errorf("sale: invalid buyerPub: %w", bErr)
		}
	}
	// Require a non-empty 32-byte hex Leaf on every sale offer so an empty Leaf can NEVER
	// bypass mandatory buyer SPV ProofBundle verification.
	if lb, lErr := hex.DecodeString(leafHex); lErr != nil || len(lb) != 32 {
		return nil, nil, nil, errors.New("sale: leafHex must be non-empty 32-byte hex")
	}
	commitBytes, err = hex.DecodeString(offer.KeyCommitment)
	if err != nil || len(commitBytes) != 32 {
		return nil, nil, nil, errors.New("sale: keyCommitment must be 32-byte hex")
	}
	saltBytes, err = hex.DecodeString(offer.SaltHex)
	if err != nil || len(saltBytes) != keyed.SaltLen {
		return nil, nil, nil, errors.New("sale: saltHex must be 4-byte BRC-369 salt hex")
	}
	ctHash, err = resolveOfferCiphertextHash(offer)
	if err != nil {
		return nil, nil, nil, err
	}
	if offer.Version < 2 {
		return nil, nil, nil, fmt.Errorf("sale: unsupported legacy offer version %d (v2 required)", offer.Version)
	}
	return commitBytes, saltBytes, ctHash, nil
}

func computeVerifyOfferDigest(offer *KeyedSaleOffer, buyerPub, leafHex string, commitBytes, saltBytes, ctHash []byte) ([]byte, error) {
	if offer.Version < 3 {
		// Prevent unsigned V3 field injection onto V2-signed offers.
		if offer.VerdictOutpoint != "" || offer.ZKProofCommit != "" ||
			(offer.CiphertextMode != "" && offer.CiphertextMode != aead.CiphertextModeBRC369) {
			return nil, errors.New("sale: V2 offer cannot carry unsigned V3 ZK/verdict/ciphertextMode fields")
		}
		return OfferDigestV2(offer.Config, buyerPub, leafHex, offer.ExpiresAt, commitBytes, saltBytes, ctHash)
	}
	if offer.ZKProofCommit != "" {
		if b, dErr := hex.DecodeString(offer.ZKProofCommit); dErr != nil || len(b) != 32 {
			return nil, errors.New("sale: zkProofCommit must be 32-byte hex")
		}
	}
	return OfferDigestV3(
		offer.Config, buyerPub, leafHex, offer.ExpiresAt,
		commitBytes, saltBytes, ctHash,
		offer.VerdictOutpoint, offer.ZKProofCommit, offer.CiphertextMode,
	)
}

// VerifySaleOffer validates expiry, exact cryptographic field lengths, canonical compressed pubkey,
// low-S DER signature (binding keyCommitment, salt, ciphertext hash, and V3 ZK/Gear2 fields), and the DisclosureSale artifact ID.
func VerifySaleOffer(offer *KeyedSaleOffer, buyerPub, leafHex string) error {
	if offer == nil {
		return errors.New("sale: nil offer")
	}
	commitBytes, saltBytes, ctHash, err := verifySaleOfferFields(offer, buyerPub, leafHex)
	if err != nil {
		return err
	}
	digest, err := computeVerifyOfferDigest(offer, buyerPub, leafHex, commitBytes, saltBytes, ctHash)
	if err != nil {
		return err
	}
	if err := core.FastVerifyStrictHex(offer.SellerPub, offer.OfferSig, digest); err != nil {
		if errors.Is(err, core.ErrNonCanonicalDER) || errors.Is(err, core.ErrHighSSignature) {
			return fmt.Errorf("sale: invalid offerSig: %w", err)
		}
		return errors.New("sale: invalid offer signature")
	}
	return nil
}

// ClaimKeyedSale verifies a released 32-byte BRC-369 content key against the unified
// DisclosureSale hWrapped == BRC-369 keyed.Commitment(k) commitment (F-05),
// validates scalar range via keyed.CheckOpened, and decrypts the ciphertext segment
// using either legacy BRC-369 or ZK-verifiable Poseidon2-Duplex AEAD.
func ClaimKeyedSale(offer *KeyedSaleOffer, releasedKey []byte) ([]byte, error) {
	if offer == nil {
		return nil, errors.New("sale: nil offer")
	}
	if offer.Config.HWrapped != offer.KeyCommitment {
		return nil, errors.New("sale: covenant hWrapped does not match BRC-369 keyCommitment")
	}
	commitBytes, err := hex.DecodeString(offer.KeyCommitment)
	if err != nil || len(commitBytes) != 32 {
		return nil, errors.New("sale: invalid BRC-369 keyCommitment")
	}
	var commit [32]byte
	copy(commit[:], commitBytes)
	k, err := keyed.CheckOpened(releasedKey, commit)
	if err != nil {
		return nil, fmt.Errorf("sale: BRC-369 CheckOpened failed: %w", err)
	}
	defer core.Zero32Array(&k)
	saltBytes, err := hex.DecodeString(offer.SaltHex)
	if err != nil || len(saltBytes) != keyed.SaltLen {
		return nil, errors.New("sale: invalid BRC-369 salt")
	}
	var salt [keyed.SaltLen]byte
	copy(salt[:], saltBytes)
	ct, err := hex.DecodeString(offer.CiphertextHex)
	if err != nil {
		return nil, err
	}
	if offer.CiphertextSHA256 != "" && hex.EncodeToString(core.SHA256(ct)) != offer.CiphertextSHA256 {
		return nil, errors.New("sale: ciphertext SHA-256 does not match signed offer ciphertextSha256")
	}
	switch offer.CiphertextMode {
	case "", aead.CiphertextModeBRC369:
		return keyed.OpenSegment(k, salt, ct)
	case aead.CiphertextModeCompact:
		cc, uErr := aead.UnmarshalCompactCiphertext(ct)
		if uErr != nil {
			return nil, fmt.Errorf("sale: decode compact poseidon2 ciphertext: %w", uErr)
		}
		if cc.Salt4 != salt {
			return nil, errors.New("sale: compact poseidon2 salt mismatch")
		}
		return aead.OpenCompact(k, cc)
	case aead.CiphertextModeVolumetric:
		vc, uErr := aead.UnmarshalVolumetricCiphertext(ct)
		if uErr != nil {
			return nil, fmt.Errorf("sale: decode volumetric poseidon2 ciphertext: %w", uErr)
		}
		if vc.Salt4 != salt {
			return nil, errors.New("sale: volumetric poseidon2 salt mismatch")
		}
		var expectedPlainRoot fr.Element
		if strings.TrimSpace(offer.ExpectedPlainRootHex) != "" {
			rootBytes, rErr := hex.DecodeString(strings.TrimSpace(offer.ExpectedPlainRootHex))
			if rErr != nil || len(rootBytes) != 32 {
				return nil, errors.New("sale: invalid expectedPlainRootHex")
			}
			if err := expectedPlainRoot.SetBytesCanonical(rootBytes); err != nil {
				return nil, fmt.Errorf("sale: non-canonical expectedPlainRootHex: %w", err)
			}
		}
		plain, fraud, oErr := aead.OpenVolumetric(k, vc, expectedPlainRoot)
		if oErr != nil {
			if fraud != nil {
				return nil, fmt.Errorf("sale: volumetric poseidon2 chunk fraud (chunk=%d): %w", fraud.ChunkIndex, oErr)
			}
			return nil, oErr
		}
		return plain, nil
	default:
		return nil, fmt.Errorf("sale: unsupported ciphertextMode %q", offer.CiphertextMode)
	}
}
