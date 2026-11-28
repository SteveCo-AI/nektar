# nektar architecture

> [!WARNING]
> **Historical v0.1-TS documentation**: Parts of this document still reference the pre-Go TypeScript monorepo (`packages/*`, Cedar WASM, STARKs). For the current pure-Go 1.27 single-binary package map and architecture, see [AGENTS.md](../AGENTS.md) and [OPERATIONS.md](OPERATIONS.md).

nektar is a BSV-native implementation of the Merkle Automaton (arXiv:2506.13246). It is encrypted, provenance-bearing agent memory whose history is append-only and anchored. State transitions are enforced by Rúnar UTXO contracts. Everything a verifier needs ends in the BSV header chain (GEN-003).

## 1. Layers

```mermaid
flowchart TB
  subgraph L8["L8 Agent interface"]
    MCP["MCP stdio server<br/>remember · recall · prove · anchor · challenge · authorize<br/>proveMembership · verifyMembership · rotate · revoke · disclose · automaton"]
  end
  subgraph L7["L7 Reasoning"]
    RS["grounding · receipts · correction loop · audit bundle · consensus time"]
  end
  subgraph L6["L6 Policy"]
    CED["Cedar (WASM) + SymCC proof"]
    DAG["Policy DAG (stratified Datalog)"]
  end
  subgraph L5["L5 Graph"]
    AORG["AORG · refinement · instancing/delegation"]
  end
  subgraph L4["L4 Identity & ZK"]
    ID["bindings · challenges · rotation certs · SMT revocation · custody"]
    ZKA["ZK clearance (Bulletproofs)"]
    ZKM["ZK membership (STARK over the anchored SHA-256 root)"]
  end
  subgraph L3["L3 Crypto"]
    CR["per-fragment HKDF keys · AES-256-GCM · level keyspaces · disclosure wraps"]
  end
  subgraph L2["L2 Log & verify"]
    LOG["BatchLog (append-only, promises)"]
    VER["verifyFragment (leaf→R→anchor→BUMP→headers)"]
  end
  subgraph L1["L1 Anchoring (Rúnar contracts)"]
    ANC["NektarAnchor — one head UTXO per shard"]
    AUT["NektarAutomaton — δ enforced on-chain"]
  end
  subgraph L0["L0 BSV"]
    TN["Teranode (Chronicle) · headers · BEEF/BUMP · hosts serve tm_* lanes"]
  end
  MCP --> RS --> DAG --> AORG
  MCP --> CED
  MCP --> ZKA & ZKM & ID
  AORG --> LOG
  CR --> LOG
  LOG --> ANC --> TN
  AUT --> TN
  VER --> TN
  ZKM --> VER
```

## 2. Package graph

```mermaid
flowchart LR
  core --> chain
  core --> log
  core --> contracts
  contracts --> anchor
  chain --> anchor
  log --> anchor
  identity --> anchor
  chain --> bstack
  contracts --> verify
  chain --> verify
  core --> crypto
  core --> identity
  crypto --> zk
  contracts --> zk
  identity --> zk
  datalog --> aorg["graph"]
  identity --> aorg
  contracts --> automaton
  anchor --> automaton
  anchor & bstack & verify & crypto & identity & zk & aorg & datalog & policy & automaton --> mcp
  mcp & aorg & verify & datalog --> reasoning
  mcp & reasoning --> e2e
  mcp & zk & automaton & identity --> fuzz
```

## 3. Write path: remember → batch → anchor

```mermaid
sequenceDiagram
  autonumber
  participant A as Agent
  participant M as NektarMemory
  participant L as BatchLog
  participant C as AnchorChain (Rúnar)
  participant T as Teranode
  A->>M: remember(shard, d, provenance, level)
  M->>M: hdp = H(d‖p) · E = AES-GCM(k_frag(level), d)
  M->>L: append(fragment) — dedup by hdp
  L-->>A: signed inclusion promise (seq, leaf)
  Note over L: batch closes (count policy, ≤ 65,536 leaves)
  M->>M: R = dsha256-Merkle(leaves)
  M->>C: anchor(size, R)
  C->>C: fresh contract from decoded head · sign append
  C->>T: tx spends head UTXO → new head (n+1, R' = H(tag‖R'‖R‖size))
  T-->>C: accepted (script-evaluated) · later mined → BUMP
```

## 4. Read path: recall with identity, ZK clearance, Cedar and DAG

```mermaid
sequenceDiagram
  autonumber
  participant B as Reader B
  participant M as NektarMemory
  participant Z as ZK clearance verifier
  participant P as Cedar + Policy DAG
  participant V as verifyFragment
  B->>M: challenge()
  M-->>B: nonce (issued here, 5 min)
  B->>M: recall(shard, seq, identity{binding, sig(nonce)}, zk{commitment, proof, transcript})
  M->>M: verifiedCaller: binding.pubkey = pubkey · nonce issued & fresh · sig ok
  M->>Z: authority ∈ trusted · holder = caller · transcript scope = shard/seq · not replayed · range proof
  M->>P: Cedar(principal = hash160(pk), level = PROVEN level) ∧ DAG derives permit ∧ no conflict
  M->>V: proof bundle → anchor → BUMP → headers
  alt every gate passes
    M->>M: decrypt with the level key (only now)
    M-->>B: plaintext + receipt (zk, cedar, dag root, derivation hash, truth note)
  else any gate fails
    M-->>B: no plaintext, no ciphertext · specific reason
  end
```

## 5. Anchor contract state machine (`NektarAnchor`)

```mermaid
stateDiagram-v2
  [*] --> Head0: deploy (genesis, n=0, owner pk0)
  Head0 --> HeadN: append(sig_owner, R, size) — n+1, R' chained
  HeadN --> HeadN: append — spends the head UTXO (no fork possible)
  HeadN --> HeadN: rotate(sig_owner, newOwnerPkh) — n, R, R' unchanged
  note right of HeadN
    shard id = hash160(genesisOwner), stable across rotations
    wrong signer / n / R' / tag → script fails (Teranode rejects)
  end note
```

## 6. Automaton contract (`NektarAutomaton`)

```mermaid
stateDiagram-v2
  [*] --> Running: deploy(q0, deltaRoot, finalRoot)
  Running --> Running: step(sig, from = q, sym, to, outHash, δ-path) — (from, sym, to) ∈ δ
  Running --> Halted: halt(sig, F-path) — q ∈ F
  Halted --> [*]
  note right of Running
    δ and F are Merkle-committed (depth 4, 16 entries each)
    no nested IFs over the table (AUT-007) · 1,007-byte locking script
    halt continues state (runar 0.4.6 terminal-method caveat)
  end note
```

## 7. Identity, rotation and revocation

```mermaid
flowchart LR
  pk0["owner pk⁰ (genesis)"] -- "rotation cert C¹ = Sign_pk⁰(H(pk⁰‖pk¹‖t))" --> pk1["pk¹"]
  pk1 -- "C²" --> pk2["pk²"]
  pk1 -. "NektarAnchor.rotate (on-chain)" .-> head["anchor head ownerPkh"]
  pk0 -- "derive_key(pk⁰)" --> smt["revocation SMT (2²⁵⁶ keys)"]
  smt -- "root anchored" --> chain[("BSV")]
  cert["cert log"] -- "anchored" --> chain
  verifier["verifier"] -- "inclusion / non-inclusion proof vs anchored root" --> smt
```

## 8. ZK: membership and clearance over one query

```mermaid
flowchart TB
  q["verifier issues zkQuery {nonce, verifierId}"] --> qid["queryId = dsha256(tag‖nonce‖verifierId) — single use"]
  subgraph holder["holder (secrets: leaf, index, path, level, opening)"]
    mem["ZK-STARK (RISC Zero): dsha256-Merkle(leaf, index, path) = R_n<br/>journal = (R_n, size, queryId) — no trusted setup"]
    clr["Bulletproof: level − required ≥ 0 on C = ℓG + rH<br/>(C signed by a trusted authority, bound to holder pk)"]
  end
  qid --> mem & clr
  mem --> v1["verifyMembershipAnchoredStark: pinned program · R_n/size = SPV-verified anchor of our shard · canonical chain · queryId issued + unused"]
  clr --> v2["verifyClearance: trusted authority · holder = verified caller · transcript scope · single use"]
  v1 & v2 --> comb["verifyCombined: same nonce, same queryId"]
```

## 9. Instance synchronisation — bstack carriers

```mermaid
sequenceDiagram
  participant A as agent A
  participant H1 as host 1 (tm_nektar_* lanes)
  participant H2 as host 2 (tm_nektar_* lanes)
  participant B as agent B
  A->>H1: signed carrier (funding-tree spend, expiry)
  A->>H2: same carrier
  Note over H1,H2: host module admits only proven-tree carriers,<br/>fresh signatures, unexpired artifacts
  B->>H1: read lane
  B->>H2: read lane (parallel, quorum)
  H1 & H2-->>B: envelopes / records
  Note over B: verifies signatures + BEEF/SPV locally —<br/>hosts are relays, never trust roots
```

Artifacts move as carriers on `tm_*` lanes admitted by each host's module —
wants/offers on `tm_nektar_<net>_<lane>`, deal envelopes via bbox, identity
records via bfinger (`tm_finger`), journals via blogs (`tm_log_*`). Knowledge
shards transfer as verified packs over `/v1/pack/{shard}` or `importShard` —
there is no chain-side UTXO sync between hosts; the old GASP overlay sync was
removed with the rendezvous transport.

Everything on these lanes is a stock Lightweb encoding; nektar adds no custom
envelope or record format:

- **Market artifacts** are canonical `nkt1` records — a CBOR record
  (`{1: kind, 2: body}` plus preserved extension keys) claiming the `nkt1`
  magic, so any stock `recordReader` walks them. The legacy JSON payload is
  still accepted on decode, and `NEKTAR_MARKET_V1=1` opts back out of v2.
- **Deal envelopes** are stock bbox records — BRC-78 sealed, opened by the
  counterparty's wallet only. Stock plaintext members carry nektar content
  (`nektar:` object) and evidence pointers ride the stock `refs[]` member
  (`{url, sha256, length}` — https/uhrp URLs only, per stock admission).
- **Objects are content-addressed**: packs, evidence bundles, and proofs are
  written to bstore AND as CHIRP closures (`chirp://<identifier>`); refs
  carry both the `chirp` URI and the keyed `{bucket, key, sha256, size}`.
  Readers resolve CHIRP first and verify the closure, then fall back to the
  keyed ref — every unsigned read is digest-verified either way. The
  operator's `/v1/pack/{shard}` origin is a compatibility fallback, not the
  data plane.
- **Discovery is committed**: the operator's bfinger record `refs` advertises
  the `nektar-packs` store — an RFC-6962 root over member commitments. Each
  pack is a kind-5 sub-record (its carrier commitment is the member); a
  kind-6 manifest lists members once count > 1 and `refs.head` points at it.
  A reader holding only the operator pubkey resolves the whole store through
  `ls_finger` — `resolveFinger` surfaces the record's decoded `refs`, and
  `resolveStoreMembers` walks `{identityKey, carrier: head}` (the third stock
  question class) to the member records — no `/.well-known` or origin
  dependency.

Object reads share one resolver (`fetchObjectByRef`): CHIRP signed → CHIRP
unsigned → keyed signed → keyed unsigned. `delivered` envelopes carry the
pack's plaintext `refs[]`; receipts carry `proofStore` locators so ZK proof
bytes resolve via `chirp/<commit>` with no origin call. Residual refs gaps:
stock `refs[]` admit https/uhrp only, so a local http gateway can't ride an
envelope ref (the message fields still carry everything).

**Payments** use two stock rails, each where it fits. x402-style tool/quote
invoices settle through the stock `LedgerReceiver` — `payments.jsonl` (the
stock `LedgerFile` name and line format) in the data dir, claimed atomically:
a txid replay AND a conflicting input spend are both refused. Deal payments
keep the NektarAnchor sale escrow covenant: it is the application primitive
(timeout refund, disclosure binding) that no stock rail replaces, so envelope
`Payment`/`checkPayment` is not bolted on as a parallel stream. `PaymentGate`/
`decidePayment`/`LedgerReceiver`-as-envelope-payee stay unadopted — they gate
a stock host engine's paid question classes, and nektar runs no stock host;
`LookupFront` stays unadopted for the same reason (client, not front
operator). `keyed` is Go-only at the vendored upstream versions with no TS
twin, so fragment keys remain the local HKDF scheme (divergence recorded in
the plan).

Residual central dependencies are infrastructure, not application servers:
the broadcaster, a WoC/chaintracks tip source, the regtest node, and the
deployment's S3/bstore gateway — all replaceable, none trusted with content
or settlement truth.

## 10. Reasoning, correction and audit

```mermaid
flowchart LR
  ans["model answer (claims + citations)"] --> g["ground(): quote or Datalog entailment from VERIFIED fragments"]
  g --> rcp["receipt = H(answer‖refs‖check‖model id‖time‖grounding hash) → anchored"]
  rcp --> idx["citation index"]
  rev["source revised (new record)"] --> idx
  idx --> corr["onRevision: re-ground → withdrawn claims → correction anchored"]
  rcp --> bundle["audit bundle: output → fragments → signers → policy path → anchors"]
  bundle --> off["verifyAuditBundle(headers, OUR policy DAG) — offline"]
```

## 11. Data model

```mermaid
classDiagram
  class Fragment { d: bytes (plaintext, dropped when encrypted) p: Provenance hdp = H(d‖p) E: AES-GCM ciphertext }
  class Provenance { source time signature modelId }
  class LogRecord { shard seq leaf hdp level batchIndex leafIndex anchorTxid }
  class AnchorState { genesisOwner n size R Rp tagRprime ownerPkh }
  class ProofBundle { shard n size leaf leafIndex path anchor chainTail anchorBEEF }
  class Vertex { kind phi sigma t context h }
  class Edge { from to rule e = H(from‖to‖rule) }
  class Receipt { answer fragmentRefs checkResult modelId timestamp groundingReportHash truthNote }
  class AuditBundle { receipt receiptHash fragments signers policy }
  Fragment --> Provenance
  LogRecord --> Fragment
  LogRecord --> AnchorState : batchIndex → n
  ProofBundle --> AnchorState
  Vertex --> Edge
  AuditBundle --> Receipt
  AuditBundle --> ProofBundle
```

## 12. Deployment

```mermaid
flowchart LR
  subgraph host["operator host"]
    subgraph nektar["nektar (docker compose)"]
      mcp["nektar-mcp (stdio)"]
      demo["demo client (health/smoke)"]
    end
    subgraph tn["Teranode regtest (pnpm stack:up)"]
      prop["propagation :8833"]
      asset["asset API :8090 (block_legacy)"]
      rpc["RPC :9292 (headers)"]
      pg[("postgres")]
      ae[("aerospike")]
      kf[("kafka")]
    end
    st[(".state/ treasury, reserve — gitignored")]
  end
  client["Claude Desktop / local Qwen (OpenAI-compatible)"] -- MCP --> mcp
  mcp -- broadcast --> prop
  mcp -- BUMP --> asset
  mcp -- headers --> rpc
  mcp --- st
```

## 13. Checkpoints, promise monitor, finality and the HTTP surface

```mermaid
flowchart LR
  w["remember (signed provenance verified)"] --> pr["inclusion promise (seq, leaf, sig)"]
  w --> b["batch close: leaves · age · bytes · cost"] --> a["anchor (Rúnar spend)"]
  a --> cp["signed checkpoint (logId, size, n, R, R', time, txid)"]
  pr --> mon["PromiseMonitor (max merge delay)"]
  cp --> mon
  mon --> met["/v1/metrics → ops/alerts.yml"]
  a --> fin["anchorStatus: pending → mined(k) → final(depth)"]
  fin --> rd["recall(requireFinal)"]
  cp --> api["/v1/checkpoint/{shard}"]
  a --> api2["/v1/proof/{shard}/{seq}"]
  sec[("securityStore: challenges · transcripts · issued ZK queries · revocations")] --- rd
```

## 14. Test and release pipeline

```mermaid
flowchart LR
  b["pnpm -r build"] --> d["pnpm check:deps"] --> t["pnpm -r test (unit · contract · integration · fuzz)"] --> r["pnpm reproduce (vectors, vkey)"] --> e["pnpm e2e (offline, full paper)"] --> rg["NEKTAR_NETWORK=regtest pnpm e2e ×3"]
  t -.-> f["pnpm formal (TLC)"]
  t -.-> s["pnpm cedar:symcc (SymCC + cvc5)"]
  t -.-> v["pnpm smt:vectors (Rust oracle)"]
  rg --> img["docker build (clean-checkout gate)"]
```

## Key decisions (ADR summary)

| ADR | Decision                                                                                                                                                                                                                                                                                                                                      |
| --- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 001 | TypeScript on `@bsv/sdk`; Rust references used as vector oracles (SMT run via Docker cargo)                                                                                                                                                                                                                                                   |
| 002 | Double-SHA-256 Merkle, odd self-pairing, leaf count committed                                                                                                                                                                                                                                                                                 |
| 003 | Trillian is a design reference only; fork-freedom comes from the head UTXO                                                                                                                                                                                                                                                                    |
| 011 | Standard BSV stack (Teranode, overlay, BEEF/BUMP) replaces custom chain code                                                                                                                                                                                                                                                                  |
| 012 | One anchor UTXO per shard; every successor spends it (Rúnar `NektarAnchor`)                                                                                                                                                                                                                                                                   |
| 013 | Standard BEEF/BUMP proofs (no patented proof-entity formats)                                                                                                                                                                                                                                                                                  |
| 014 | BRC-42-style key derivation, level as KDF namespace                                                                                                                                                                                                                                                                                           |
| 015 | ~~ZK membership over a Poseidon companion tree whose root rides in the anchor~~ — **superseded by ADR-020**                                                                                                                                                                                                                                   |
| 016 | Horizontal sharding; shards never coordinate                                                                                                                                                                                                                                                                                                  |
| 017 | Automaton δ and F Merkle-committed in the Rúnar state; every method continues state                                                                                                                                                                                                                                                           |
| 018 | One `@bsv/sdk` version across the dependency graph (pnpm overrides)                                                                                                                                                                                                                                                                           |
| 019 | Verifier-issued challenges; clearance holder-bound and authority-pinned; the Cedar level comes only from a verified ZK proof                                                                                                                                                                                                                  |
| 020 | ZK membership as Wright §13 specifies: **one** double-SHA-256 tree (the anchored R_n), proven with a transparent **ZK-STARK** (RISC Zero 3.0.3 succinct receipt; Fiat–Shamir, FRI, no trusted setup), verified off-chain (WASM) against the SPV-verified anchor with a pinned program ID and a verifier-issued single-use queryId. See below. |
| 021 | One repair substrate: every multi-host fan-out leg produces per-host repair rows via `trackFanout`/`queueRepairs` keyed on the journaled carrier — envelopes, artifacts, log batches, mined-log publishes and finger sub-records alike. See below.                                                                                            |
| 022 | `@nektar/bstack` surface grouped by consumer: the wire contract a counterparty implements (envelopes, codecs, queries), the delivery plane that runs it (lanes, trees, hosts, journal), and the sandbox-host module — named exports, no star surface. See below.                                                                              |
| 023 | The memory domain sits behind a package boundary (`@nektar/memory`): the layer chain and ops port interfaces live in the package; the concrete `*Ops` impls and composition stay in `mcp`. See below.                                                                                                                                         |

### ADR-020 — hash-based STARK over the anchored SHA-256 tree

**Context.** Wright §13 / App. C define π = ZKMerkleProve(h_j, R_n, P_j) over the tree anchored on-chain. H is "a collision-resistant hash, e.g., SHA-256". Proofs are non-interactive via Fiat–Shamir. Only "public parameters for H, ZKProve, ZKAccess" are needed, with no central authority. ADR-015 departed from this in two ways:

- a second (Poseidon) tree, whose equality with R_n was never proven;
- a Groth16 trusted setup.

**Options evaluated (measured or documented, Nov 2026).**

| Option                                                                                                          | Finding                                                                                                                                                                                                                                                           |
| --------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| SP1 (Plonky3 STARK) — the BSV-stack choice (Rúnar ships an SP1 FRI verifier; BSVM verifies SP1 STARKs on-chain) | **Rejected:** Succinct's security model states "individual STARK proofs in SP1 do not currently satisfy the zero-knowledge property". Only the Groth16/PLONK wrapper is ZK, which reintroduces a trusted setup. A non-ZK proof would leak the leaf, breaking §13. |
| RISC Zero succinct receipt                                                                                      | **Chosen:** documented as a zero-knowledge STARK (DEEP-ALI + FRI, trace noise added; "hides all program inputs"). Composite receipts leak the trace length, so only succinct receipts are accepted.                                                               |
| Noir/UltraHonk                                                                                                  | Not chosen: universal setup (KZG), so not hash-only.                                                                                                                                                                                                              |
| Bulletproofs over SHA-256                                                                                       | Transparent, but impractical prover cost at depth 16.                                                                                                                                                                                                             |

**Measured on this machine** (CPU only, prover in Docker; spike `tools/stark/`):

- **Program:** reproduces `core/merkle.ts` for all 561 leaf positions of sizes 1..33, and refuses index ≥ size, a short path, a broken odd self-pair and a foreign leaf at the odd position.
- **Real Teranode anchor** `662e9ae9…7a77`:
  - prove **34.9 s**, succinct receipt **224 KB**;
  - WASM verify in native Node **37–83 ms**;
  - the proven root equals the anchored R and the size equals the anchored size.
- **WASM verifier rejects:** a tampered receipt, a swapped header root or queryId, and a foreign program ID.

**On-chain verification:** not available for RISC Zero receipts in Rúnar, which only has an SP1 FRI verifier. Verification stays off-chain against the SPV-verified anchor, which §13 permits ("executable on-chain if necessary").

**Consequences:**

- the Poseidon tree, the Groth16 circuits and ceremony, and the anchor's `poseidonRoot` are removed (NektarAnchor v3, fresh regtest chains);
- the nullifier is replaced by a verifier-issued single-use queryId;
- proofs are larger (224 KB vs 389 B, all off-chain);
- proving is slower (≈35–50 s per proof on CPU);
- trust moves from a ceremony to the RISC Zero implementation plus the pinned program ID.

### ADR-021 — one repair substrate for every fan-out leg

**Context.** Three delivery semantics had accreted for the same host set: `publishArtifact`/`sendBox` produced per-host repair rows through `trackFanout`, `publishFinger` reconciled on its own schedule, and numbered `appendLog`/`anchorLog`/`publishMinedLog` batches produced none — a host that missed batch N kept a permanent replica gap that reader-side fanout masked but nothing repaired.

**Decision.** Every multi-host submission reports its per-leg outcome (`{ ok, missed }`) and the caller queues a repair row keyed on the journaled carrier (`log:{stream}:{seq}`, `logpub:{stream}:{txid}`, `finger:sub:{kind}:{id}`). The journal stays the retry layer; sends keep `retryWaits: []` so a dead host never sleeps the message path.

**Consequences.** Missed hosts converge on the same mechanism for every stream type; gap repair is visible in `deals {operationId}` instead of silent; new fan-outs must return `missed` — a publish that hides leg outcomes is a lintable smell.

### ADR-022 — bstack surface grouped by consumer

**Context.** `bstack/src/index.ts` star-exported every module, so wire contracts (`market-wire`, `box`, `log` codecs) were indistinguishable from plane internals (`journal`, `trees`, host plumbing) at the boundary — an interop implementer could not tell which exports _are_ the protocol, and knip/depcruise cannot police a star surface.

**Decision.** The index lists named exports in three groups: the wire contract a counterparty implements, the delivery plane that runs it, and the sandbox-host module an overlay loads. Adding to the first group is a wire-contract decision, not a drive-by export.

**Consequences.** The public surface is enumerable and reviewable; star exports inside `src/` remain banned by convention (new `export *` in bstack is a review flag).

### ADR-023 — memory domain behind a package boundary

**Context.** `@nektar/mcp` concentrated three subsystems — the memory domain (`memory/` + the `*ops` modules it wires, ≈5k LOC), the protocol surface (`server`/`http`/`dispatch`), and runtime assembly — carrying ~40% of all churn with the widest fan-out in the repo. The god-file is already gone (`memory.ts` 1976→315-line facade over a layer chain); the remaining hazard is that the most-changed package is also the widest blast-radius.

**Decision.** `@nektar/memory` is the domain boundary — executed. The seam resolved the second way: the ops port interfaces moved with the domain (`ports.ts`) while the concrete `*Ops` impls stayed in `mcp`, wired at the composition root (`mcp/src/memory.ts`). The subtree's `mcp`-root imports went to zero, so the extraction moved coupling, not just files.

**Consequences.** `mcp` sheds the layer chain (11239→9138 LOC; `@nektar/memory` enters at 2394) and the memory model is importable without the app tier; `check:arch` carries the new package's edges and `mcp`'s residual is the composition root plus the concrete `*Ops` impls, not domain coupling.
