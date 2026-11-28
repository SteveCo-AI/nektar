package clearance

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	bn254p2 "github.com/consensys/gnark-crypto/ecc/bn254/fr/poseidon2"
	"github.com/consensys/gnark-crypto/ecc/bn254/twistededwards"
	"github.com/consensys/gnark-crypto/ecc/bn254/twistededwards/eddsa"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// Credential is an authority-signed BabyJubjub EdDSA clearance certificate usable inside AnchoredMembershipAndClearanceCircuit.
type Credential struct {
	AuthorityPubHex string `json:"authorityPubHex"` // 32-byte compressed BabyJubjub pubkey hex
	HolderPubHex    string `json:"holderPubHex"`    // 32-byte compressed BabyJubjub pubkey hex
	HolderPubXHex   string `json:"holderPubXHex"`
	HolderPubYHex   string `json:"holderPubYHex"`
	ShardScope      string `json:"shardScope"`
	Level           uint8  `json:"level"`
	ExpiryUnix      uint64 `json:"expiryUnix"`
	SigHex          string `json:"sigHex"` // 64-byte BabyJubjub EdDSA signature hex
}

// KeyPair holds a BabyJubjub EdDSA authority or holder keypair (BN254 embedded twisted Edwards curve).
type KeyPair struct {
	Priv *eddsa.PrivateKey
	Pub  eddsa.PublicKey
}

// GenerateKeyPair samples a fresh BabyJubjub EdDSA keypair from crypto/rand (fail-closed on RNG error).
func GenerateKeyPair() (*KeyPair, error) {
	priv, err := eddsa.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("zk/clearance: generate key: %w", err)
	}
	return &KeyPair{Priv: priv, Pub: priv.PublicKey}, nil
}

// HolderKeyFromSecret deterministically derives the BabyJubjub holder public point [secret]*Base matching the circuit.
func HolderKeyFromSecret(secret *big.Int) (twistededwards.PointAffine, error) {
	if secret == nil || secret.Sign() <= 0 {
		return twistededwards.PointAffine{}, errors.New("zk/clearance: holder secret must be positive")
	}
	curve := twistededwards.GetEdwardsCurve()
	var pt twistededwards.PointAffine
	pt.ScalarMultiplication(&curve.Base, secret)
	return pt, nil
}

// SampleHolderSecret draws a random 248-bit scalar in [1, l) suitable for BabyJubjub scalar multiplication and Poseidon2 nullifiers.
func SampleHolderSecret() (*big.Int, error) {
	var buf [31]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return nil, fmt.Errorf("zk/clearance: sample holder secret: %w", err)
	}
	s := new(big.Int).SetBytes(buf[:])
	if s.Sign() == 0 {
		s.SetInt64(1)
	}
	return s, nil
}

// ScopeHash maps a shardScope string (e.g. "*" or "medical-records") to a canonical BN254 Fr element.
func ScopeHash(shardScope string) fr.Element {
	if shardScope == "" {
		shardScope = "*"
	}
	return poseidon2.HashTagToFr("nektar:zk:scope:" + shardScope)
}

// CredentialDigest computes the canonical BN254 Fr digest signed by the clearance authority:
// Poseidon2(DomZKCred, holderX, holderY, level, expiryUnix, scopeHash).
func CredentialDigest(holderX, holderY fr.Element, level uint8, expiryUnix uint64, shardScope string) fr.Element {
	var lvlFr, expFr fr.Element
	lvlFr.SetUint64(uint64(level))
	expFr.SetUint64(expiryUnix)
	return poseidon2.Hash(poseidon2.DomZKCred, holderX, holderY, lvlFr, expFr, ScopeHash(shardScope))
}

// Issue signs a clearance Credential for holderPt at level valid until expiryUnix using authority.Priv.
func Issue(authority *KeyPair, holderPt twistededwards.PointAffine, shardScope string, level uint8, expiryUnix uint64) (*Credential, error) {
	if authority == nil || authority.Priv == nil {
		return nil, errors.New("zk/clearance: authority private key is required")
	}
	msgFr := CredentialDigest(holderPt.X, holderPt.Y, level, expiryUnix, shardScope)
	msgBytes := msgFr.Bytes()
	sig, err := authority.Priv.Sign(msgBytes[:], bn254p2.NewMerkleDamgardHasher())
	if err != nil {
		return nil, fmt.Errorf("zk/clearance: sign credential: %w", err)
	}
	authBytes := authority.Pub.Bytes()
	holderBytes := holderPt.Bytes()
	return &Credential{
		AuthorityPubHex: hex.EncodeToString(authBytes),
		HolderPubHex:    hex.EncodeToString(holderBytes[:]),
		HolderPubXHex:   poseidon2.FrToHex(holderPt.X),
		HolderPubYHex:   poseidon2.FrToHex(holderPt.Y),
		ShardScope:      shardScope,
		Level:           level,
		ExpiryUnix:      expiryUnix,
		SigHex:          hex.EncodeToString(sig),
	}, nil
}

// Verify checks a Credential's BabyJubjub EdDSA signature off-chain.
func Verify(cred *Credential) error {
	if cred == nil {
		return errors.New("zk/clearance: nil credential")
	}
	authRaw, err := hex.DecodeString(cred.AuthorityPubHex)
	if err != nil {
		return fmt.Errorf("zk/clearance: decode authority pub: %w", err)
	}
	var authPub eddsa.PublicKey
	if _, err := authPub.SetBytes(authRaw); err != nil {
		return fmt.Errorf("zk/clearance: parse authority pub: %w", err)
	}
	hx, err := poseidon2.HexToFr(cred.HolderPubXHex)
	if err != nil {
		return fmt.Errorf("zk/clearance: parse holder X: %w", err)
	}
	hy, err := poseidon2.HexToFr(cred.HolderPubYHex)
	if err != nil {
		return fmt.Errorf("zk/clearance: parse holder Y: %w", err)
	}
	sigRaw, err := hex.DecodeString(cred.SigHex)
	if err != nil {
		return fmt.Errorf("zk/clearance: decode sig: %w", err)
	}
	msgFr := CredentialDigest(hx, hy, cred.Level, cred.ExpiryUnix, cred.ShardScope)
	msgBytes := msgFr.Bytes()
	ok, err := authPub.Verify(sigRaw, msgBytes[:], bn254p2.NewMerkleDamgardHasher())
	if err != nil {
		return fmt.Errorf("zk/clearance: verify eddsa: %w", err)
	}
	if !ok {
		return errors.New("zk/clearance: invalid authority EdDSA signature")
	}
	return nil
}

// ComputeNullifier computes the single-use anti-replay nullifier bound to (holderSecret, queryID).
func ComputeNullifier(holderSecret *big.Int, queryID [32]byte) fr.Element {
	var secFr fr.Element
	secFr.SetBigInt(holderSecret)
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(queryID[:])
	return poseidon2.Hash(poseidon2.DomZKQuery, secFr, qLo, qHi)
}
