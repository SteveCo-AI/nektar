# The precise version — sealing, receipts, Pure-Go ZK, and L1 settlement

Everything stated strictly as implemented in the Pure-Go `nektar` v0.1 single binary (`CGO_ENABLED=0`, zero sidecars).

## Sealing (writes & ZK-Fingerprint)

- Records are appended to local WAL-mode SQLite (`nektar.sqlite`); private fragments seal under strictly disjoint per-tier HKDF keys (`clka-brc369-v2` in `internal/lattice`) bound to the active `PolicyHash`. Each batch commits BOTH its SHA-256 Merkle root `R` (for offline SPV citations) AND a Poseidon2 algebraic `ZKRoot` (`Poseidon2` over BN254 `Fr`, fixed depth 20 = 1,048,576 leaves/batch), `HeadStepStateQ`, and the 256-bit `RevocationSMTRoot` inside `NektarAnchor.StateHash` via `ComputeBatchMetaHashV3`.
- Anchors carry `n` (sequence) and `size`; the head is pinned by Rúnar covenant introspection (`OP_PUSH_TX` + `hashPrevouts`/`hashOutputs`), and `VerifyFragment` recomputes $R'_n$, $Q_n$, and MMR continuity from genesis to tip.

## Receipts (reads & private ZK receipts)

- Standard `recall` + `groundedAnswer` enforces Verify-Before-Decrypt (`VerifyFragment` SPV before opening ciphertexts), checks ancestor contradiction freedom (§15), evaluates conjoined `Cedar ∧ PolicyDAG` authorization (§14), and returns claims grounded by verbatim quote or stratified Google Mangle Datalog derivation (including §12 `consensus_time/2`), signed and committed into a `nektarr1.*` receipt (exportable as a standalone SQLite-free `AuditBundle` via `nektar verify -export-bundle`).
- **Private ZK Receipts (`privateMode: true`):** Redacts raw `FragmentRefs` from the public receipt while requiring a pinned BabyJubjub EdDSA authority credential and attaching BN254 PLONK `ZKAttestations` (`AnchoredMembershipAndClearanceCircuit`) for **every** cited fragment (CBOR keys `19` & `22`). Proof bytes (`<= 64 KiB`, hash-verified on read) are served at `GET /v1/zkproof/{commit}`. Anti-replay is enforced via SQLite `zk_nullifiers` and receipt nullifier bindings.
- **Honesty Rule:** Proofs establish **recorded + unaltered + derivable + encrypted-to-key** — never that a memory's content is objectively true, and model identity is _declared_, not zkML-proven. `TruthNote` is never omitted.

## Pure-Go Zero Knowledge (`internal/zk` — `consensys/gnark` BN254 + Poseidon2)

All legacy RISC Zero STARK, Bulletproof, nChain BLS12-381 `zkscript`, and Docker watcher sidecars are replaced by a single pure-Go `consensys/gnark` engine (`CGO_ENABLED=0`, Apache-2.0) with two verification gears:

| Circuit / Mode | Proving System | What It Proves | Typical Artifacts |
| --- | --- | --- | --- |
| `BlindCapsuleSaleCompact` (`blind_sale_compact_v1`) | Gear 1: BN254 PLONK (Universal KZG SRS) | Fragment leaf is in BSV-anchored `ZKRoot`, satisfies `index < batchSize`, encrypts under Poseidon2-Duplex AEAD key `k`, and binds `SHA256(k) == HWrapped` (pure-bit 2-block SHA-256, zero BSB22 commitments) + buyer `zkNonce` + `minUnits` | `~520 B` raw PLONK proof (`~1.6 KiB` CBOR envelope); verified in milliseconds before buyer funds 1 sat |
| `BlindCapsuleSaleVolumetric` (`blind_sale_volumetric_v1`) | Gear 1: BN254 PLONK | Same anchored inclusion + BRC-369 `SHA256(k) == HWrapped` binding for > 4,092 B capsules via `ChunkRoot` + spot-checked chunk (chunk fraud independently verifiable via `aead.VerifyChunkFraud`) | `~520 B` PLONK proof + chunked Poseidon2-AEAD payload |
| `AnchoredMembershipAndClearance` (`membership_clearance_v1`) | Gear 1: BN254 PLONK | Leaf is in anchored `ZKRoot`, holder holds authority-signed BabyJubjub EdDSA credential with `level >= requiredLevel` and `nowUnix <= expiryUnix`, and binds single-use `Nullifier` | `~520 B` PLONK proof; served at `/v1/zkproof/{commit}` |
| `PrivateDerivation` (`private_derivation_v1`) | Gear 1: BN254 PLONK | Private premise leaf ∈ anchored `ZKRoot` + rule leaf ∈ anchored `PolicyRoot` produce the public `ConclusionHash` without revealing premise or rule | `~520 B` PLONK proof |
| `OnChainVerdict` (`onchain_verdict_v1`) | Gear 2: Frozen BN254 Groth16 (5 public inputs) | Proves `StatementHash`, `HWrappedLo`, `HWrappedHi`, `ZKRoot`, `BatchSize` with exact 5-input MSM compatibility for BSV miner consensus verification (`len(IC) == 6`, zero BSB22 commitments) | `~164 B` Groth16 proof, `~33.9 KiB` push-only witness unlock |

## Gear 2: Watcher-Free L1 Consensus Settlement (Rúnar Covenants)

For high-value trades (`>= 50,000 sats` default via `ZKOnChainThresholdSats`, or explicit `--zk-onchain` / `zkOnChain: true`), Nektar replaces the legacy 18-field optimistic bisection game and watcher daemon with direct BSV miner verification:

| Contract (`contracts/src/*.runar.go`) | Role |
| --- | --- |
| `NektarGrothClaim` | Stateful Rúnar covenant compiled with `AssertGroth16WitnessAssistedWithMSM()` against the frozen BN254 Groth16 VK (`numPubInputs: 5`). `SettleValid` verifies the Groth16 proof directly in Bitcoin Script (miners enforce validity — zero watcher needed) and mints a `ClaimVerdict` output; `Refund` enforces depositor signature + `nLocktime >= refundAfter`. |
| `ClaimVerdict` | Stateless Rúnar covenant minted only by `NektarGrothClaim.SettleValid`. Pins `StatementHash` and `PayeePKH`; `Authorize` enforces atomic co-spend with `DisclosureSale.BuyGated`. |
| `DisclosureSale` | `BuyGated` pins `hashPrevouts` to the exact `[sale, verdict]` outpoint pair so the escrowed sats cannot be claimed via `Buy()` (F-06 bypass rejected) and settlement is consensus-impossible without spending the miner-verified `ClaimVerdict` atomically. |
| `NektarAnchor` | Enforces Metanet `R' = SHA256(TagRPrime \|\| prevR' \|\| R)`, `MmrRoot`, and `StateHash` (`ComputeBatchMetaHashV3` binding `TreeHash`, `PolicyHash`, `OntologyHash`, `ZKRoot`, `HeadStepStateQ`, and `RevocationSMTRoot`) across append-only singleton UTXO succession. |
| `NektarAutomaton` | Enforces on-chain deterministic finite-automaton transitions `(fromQ, eventHash, toQ) ∈ δ` and terminal acceptance `q ∈ F` via depth-8 double-SHA-256 Merkle proofs (`contracts/src/NektarAutomaton.runar.go`). |

## Trusted Setup & Mainnet Fail-Closed Gates

- **Gear 1 (PLONK):** Uses a single **Universal Powers-of-Tau BN254 KZG SRS** (`~/.nektar/zk/bn254_kzg_universal.srs`), SHA-256 verified on load/download (`NEKTAR_ZK_SRS_PATH`, `NEKTAR_ZK_SRS_URL` + `NEKTAR_ZK_SRS_SHA256`). Synthetic dev SRS is allowed on `memory`/`regtest`/`testnet` only and is **refused fail-closed** on `main` (`ErrMainnetDevSRSDisallowed`).
- **Gear 2 (Groth16):** Uses a circuit-specific BN254 Phase-2 MPC ceremony managed natively via `nektar zk ceremony init|contribute|verify|finalize` (`internal/zk/ceremony`). Mainnet **refuses** any dev or under-contributed Groth16 VK fail-closed (`ErrMainnetDevGroth16VK`; requires finalized transcript with `>= 3` independent contributors + public random beacon).

## What's verified vs. honest gaps

- Verified in pure Go (`CGO_ENABLED=0`, `go test -race`): Poseidon2 algebraic spine + fixed-depth 20 `ZKTree`, Compact + Volumetric Poseidon2-Duplex AEAD, all 5 `gnark` circuits (including adversarial constraint-mutation negative tests), Gear 1 CBOR wire (`OfferAd` keys `101..113` / `WantAd` keys `101..107`) + `OfferDigestV3` downgrade protection, Private ZK Receipts + SQLite anti-replay nullifiers, Phase-2 MPC ceremony round-trip, and Gear 2 `NektarGrothClaim.SettleValid` → `ClaimVerdict.Authorize` + `DisclosureSale.BuyGated` inside the real BSV Chronicle Script VM.
- Honest gaps:
  - The embedded `contracts/vk/onchain_verdict_dev.vk.json` and `NektarGrothClaim.json` artifact use a deterministic dev keypair for testnet/regtest; mainnet Gear 2 deployment requires running the public `>= 3`-contributor `nektar zk ceremony` and recompiling `NektarGrothClaim.json` against the finalized ceremony `vk.json`.
  - No external cryptographic audit has been commissioned yet.
  - ZK proves cryptographic consistency with committed leaves/keys/rules, never objective truth of fragment text or zkML model weights.
