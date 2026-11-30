# RFC-004: 1BSV Layered Multicast-Native Architecture & Full Lightweb Go Library Adoption

- **Status:** Proposed (Normative Migration Specification)
- **Target Release:** `nektar v0.2`
- **Supersedes / Modifies:** Legacy Spine-and-Leaf HTTP relay (`internal/hub/plane_brc149*.go`, `hub_sse.go`, `hub_bstore_http.go`, custom `/bbox/send` & `/bbox/inbox`), mandatory 16-nibble firehose subscriptions, and hand-rolled `bcommon` / `overlay-bridge` / `overlay-engine` / `bstack` duplicates.
- **Normative References:** All 35 documents on `https://1bsv.net` (Papers 001–017, 1BSV User Guide, bstack Overview, Patterns 001–008) and `github.com/lightwebinc/*` Go modules (`bcommon v0.40.0`, `overlay-bridge v0.18.2`, `overlay-engine v0.23.0`, `interest-relay v0.1.0`, `shard-common v0.29.0`, `bbox v0.7.2`, `bstore v0.40.0`, `bfinger v0.9.2`, `blogs v0.7.2`, `borg v0.9.0`, `bsecret v0.7.2`, `bdns v0.4.2`, `bweb v0.10.1`, `beefcat v0.2.3`, `arcade-bridge v0.1.10`).

---

## 1. Problem Statement & Audit Summary

A complete audit of Nektar `v0.1` against every paper and pattern brief on `1bsv.net` and every exported Go package in `github.com/lightwebinc/*` revealed six structural defects that prevent Nektar from operating as a true zero-gossip, 1BSV Layered Multicast application:

1. **Proprietary HTTP Pseudo-Plane Masquerading as BRC-149:**
   - `internal/hub/plane_brc149_codec.go`, `plane_brc149.go`, and `plane_brc149_client.go` implement a custom 44-byte HTTP/1.1 framing (`[8B local SQLite FlowSeq][32B TopicID][4B len][BEEF]`, media type `application/vnd.nektar.brc149-stream`) and an HTTP range query (`GET /plane/nack`).
   - This violates **Paper 006 §4.2** (BRC-149 delivery record is 36 bytes: `[32B TopicID][4B len][BEEF]`), **Paper 014** (SSM ingress-stamped flow keys, never renumbered downstream), and **Paper 015 §2** (repair via BRC-126 UDP NACK to announced caches, never renumbered per Hub).
2. **Illegal Non-BEEF JSON on the Object Plane:**
   - `internal/hub/hub_http.go:296-322` (`relayOfficeBboxToPlaneAndSpines`) and `internal/market/broker_events.go:92-99` (`handlePlaneDelivery`) place raw JSON `hub.BboxMessage` bytes into the `BEEF` field of `PlaneFrame` under `tm_nektar_bbox_<office>`.
   - This violates **Paper 006 §2 & §3.2** and **Paper 011 §5.4**: the BRC-148/149 object plane carries **only** self-identifying BEEF objects (`0100BEEF`, `01010101`, `0200BEEF`), and a real 1BSV ingress door drops non-BEEF payloads immediately on the 4-byte marker check.
3. **O(N) Unicast Fan-Out, HTTP Relay Chains & Polling Timers:**
   - **Publisher fan-out:** `internal/discovery/directory_submit.go:175-205` (`submitMarketAdParallel`) POSTs every WantAd, OfferAd (`broker_quoting.go:78`), and AnnounceAd (`directory_peers.go:65`) in parallel HTTP calls to every host in `ActiveHosts()` with per-hub piggybacked payment outputs.
   - **Leaf→Spine HTTP amplification:** Default `TransportRelay` (`hub.go:342`) forwards local BEEFs (`hub_submit.go:538`), `/bbox/send` JSON (`hub_http.go:335`), and synchronous `PUT /chirp/v1/objects/{hash}` blobs (`hub_bstore_http.go:68-84`) up to every Spine, plus pull-through `GET` caching on misses (`hub_bstore_http.go:109-160`)—recreating the exact announce-then-pull / proxy-cache pattern dismantled in **Paper 002**.
   - **Firehose over-subscription:** `Broker.electedPlaneTopics()` (`broker_events.go:63-65`) subscribes every agent to all 16 nibble lanes (`tm_nektar_<net>_0..f`), forcing fast-journal mode back onto slim SSE to avoid *"12x full-BEEF broadcast amplification"* (`broker_events.go:399-402`).
   - **Polling leaks:** `2s` host-loop watcher (`broker.go:468`), `30s` `/bbox/inbox` polling across all hosts (`broker_bbox_inbox.go:110`), `~45s` reconciliation floor (`broker.go:481`), `60s` `/v1/health` topic polling (`lane_router.go:60`), `15m` `/lookup` crawl across all hosts (`broker.go:499`).
4. **Disconnected BRC-223 Fabric Wiring:**
   - `internal/fabric/fabric.go` imports `shard-common/interest` and `interest-relay/distributor`, but `Broker.startFabricSubscriber` (`broker.go:432`) is inert unless `NEKTAR_FABRIC_UPSTREAM` is manually configured (never reading `metanet.brc223.udpAddr` from Hub `/manifest.json`), `HubInterestServer` defaults to `127.0.0.1:0`, and Leaf Hubs omit `interest-relay/relay` and `interest-relay/publish` (instead tearing down and reconnecting HTTP `/plane/stream?topics=...` on every topic change, `plane_brc149_client.go:106-132`).
5. **Bypassed `bstack` Modules (`bbox`, `bstore`, `borg`, `bsecret`, `blogs`):**
   - The Hub mounts `bbox/module`, `bstore/module`, `borg/module`, `bsecret/module`, and `blogs/module` (`hub.go:409-500`), yet Nektar's actual runtime bypasses them with custom REST endpoints (`POST /bbox/send`, `GET /bbox/inbox`, `PUT/GET /chirp/v1/objects/{hash}`) and local structs (`internal/bstack/vault.go:102` `BorgGroup`).
6. **~28% Utilization of Lightweb Go Libraries (Massive Hand-Rolled Duplication):**
   - Nektar hand-rolls `LoopGuard` (`overlay-bridge/guard`), Sovereign Header Store/Client (`overlay-bridge/headers`), `FileBlobs` + `OverlayStore` (`overlay-engine/pkg/store`), `BandOf` (`shard-common/shard`), `CarrierTreeManager` (`bcommon/producer` + `bcommon/funding`), `fees*.go` (`bcommon/termsroute` + `acceptance` + `payee` + `heldpay` + `purse`), `replay_catchup.go` (`bcommon/replay`), `handles_lightbsv.go` TOFU pins (`bcommon/knownkeys`), `directory_peers.go` HTTP lookup (`bcommon/lookup`), and `submitMarketAdParallel` (`bcommon/unicast` + `hostset`).
7. **Ingress Fee Conflict with Paper 003 & Paper 009 §6 ("Free at the Edge"):**
   - Hub Valves 1 & 3 charge BRC-105 fees on `POST /submit` and `POST /bbox/send`, forcing end-user agents to pay per-hub ingress tolls and pay O(N) piggybacked outputs. 1BSV's load-bearing economic invariant is **free publishing/ingress and free base reads at the edge**, with monetization at **delivery egress, priced rich lookups (`bcommon/termsroute`), and race-settled storage/hosting bounties (`BRC-178`)**.

---

## 2. Normative Target Architecture

### 2.1 Transport Topologies (Zero Gossip, Zero Fake HTTP Planes)

Nektar `v0.2` MUST support exactly three clean, standards-compliant transport modes (deleting `TransportRelay` HTTP pseudo-plane completely):

| Mode (`NEKTAR_HUB_TRANSPORT`) | Live Object Delivery | Dynamic Topic Interest | Publishing Path | Offline History Catch-Up |
| :--- | :--- | :--- | :--- | :--- |
| **`plane`** (1BSV Production Default) | Stock `overlay-bridge` (`v0.18.2`) terminates 1BSV BRC-149 object lane + BRC-135 header lane (`-mode=all`, `-verify=enforce`, `-topics-from=engine`). Engine propagation MUST be `OFF`. | Hub exposes `/admin/topics` (`bcommon/engineask`); `overlay-bridge` announces dynamic topics upstream over BRC-223 (`-interest-upstream`) to 1BSV edge or `interest-relay`. | Publisher emits **ONCE** to `overlay-bridge` facade (`POST /submit`) or local `interest-relay/publish`. Zero O(N) fan-out. | Explicit `bcommon/replay` (`module.Replayer`) against configured `NEKTAR_CATCHUP_PEERS`. |
| **`lan-relay`** (Multi-Agent / Leaf LAN behind 1 Tunnel) | Embedded **`interest-relay/relay` + `distributor`** terminates the site's single BRC-149 lane and fans out O(1) non-blocking BRC-149 records to local agents by BRC-223 topic interest. | Agents auto-discover `metanet.brc223.udpAddr` from Hub `/manifest.json` and run `shard-common/interest.Client` (`ANNOUNCE` / `DIGEST` / `ACK`). Leaf Hub aggregates the union upward via `interest-relay/relay`. | Agents submit **ONCE** to **`interest-relay/publish`** (`-publish-listen`), which checks ingress bounds, forwards once up-tunnel, and copies immediately to interested local siblings skipping the publisher (zero self-echo). | Explicit `bcommon/replay` against `NEKTAR_CATCHUP_PEERS`. |
| **`unicast`** (Zero-Dependency Self-Hosted / Small Fleet) | Honest point-to-point HTTP `POST /submit` via **`bcommon/unicast.Set`** + **`bcommon/hostset`** (Paper 008 §10: right answer when N ≤ 3 hosts or zero paid-tunnel policy). Hub propagation MUST remain `OFF` (no N² re-submits). | Not applicable (static host election). | Publisher uses `bcommon/unicast.Set.Send(ctx, what, topic, beef, need, confirm)`. | Explicit `bcommon/replay` against sibling hosts. |

> **Hard Wire Invariant (Paper 006 §2 & Paper 011 §5.4):**
> Every byte placed on any BRC-149 lane or submitted to `/submit` MUST be a valid self-identifying BEEF (`0100BEEF`, `01010101`, `0200BEEF`) validated by `bcommon/guard.ParseBEEF` before allocation. Non-BEEF JSON payloads on any plane topic are strictly forbidden. Every data carrier on the object plane MUST satisfy `nLockTime >= carrier.LockTime` (`4,102,444,800`, 2100-01-01 UTC) and non-final `nSequence = 0` (`bcommon/carrier` + `bcommon/verify`); mineable payments travel **only** encrypted inside `boxrec.Envelope` carriers (BRC-169) or 1-to-1 over HTTP BRC-105 (`bcommon/termsroute`).

### 2.2 Topic Addressing & Selective Interest (Killing the 16-Nibble Firehose)

1. **Retire mandatory `tm_nektar_<net>_0..f` agent firehose subscriptions.**
   - Agents MUST NOT subscribe to all 16 nibble lanes by default.
   - Market ads route purely by semantic and ontology topics:
     - `tm_nektar_<net>_dom_<slug>` (normalized domain slug)
     - `tm_nektar_<net>_ont_<id16>` (JevGraph ontology ID prefix)
     - `tm_nektar_<net>_dir` (lightweight directory / `AnnounceAd` announcements, or retired in favor of `tm_finger` + BRC-180)
   - BRC-148 top-bits sharding (`shard-common/shard`) maps `TopicID = SHA-256(topic)` to multicast groups automatically at the fabric layer without application-level nibble splitting.
2. **Single-submission multi-topic discipline (Paper 006 §4.1):**
   - Every submission MUST carry `1..15` explicit `X-Topics` (never defaulting empty `X-Topics` to `n.Topics()`!).
   - Put the primary routing topic first (open ingress delivers topic #1; authenticated ingress delivers topics #1–#3; remaining names travel as labels).
3. **Dynamic interest via `bcommon/engineask` + BRC-223:**
   - Whenever an agent adds/removes a `SellListing`, `StandingOrder`, or active domain watch, it updates its `bcommon/engineask.Asker` (`POST /admin/topics` on its local Hub) and/or `interest.Client.Set`/`Remove` (BRC-223 UDP).
   - No HTTP stream teardowns, no reconnect storms, no 2-second host-watcher tickers.

### 2.3 Real `bstack` Primitives (No Bypassing Mounted Modules)

| Domain | Legacy Nektar Mechanism (DELETE) | Target 1BSV / Lightweb Mechanism (ADOPT) |
| :--- | :--- | :--- |
| **NAT-Safe Deal Messaging** | Custom `POST /bbox/send`, `GET /bbox/inbox`, SQLite `bbox_messages`, `bbox_crypto.go`, `broker_bbox_inbox.go` 30s poll, JSON-in-`PlaneFrame` `tm_nektar_bbox_*`, `bbox_wake` SSE | **`bbox/send.Engine`** (mints unmineable BRC-169/BRC-78 `boxrec.Envelope` carriers with sealed BRC-29 payment onto `tm_bbox_<office>`) + **`bbox/reader.Client`** (verifies across hosts, detects withholding via `Listing.Agree()`, retires everywhere via `Engine.Receipt`). Delivered in real time on `tm_bbox_<office>` via BRC-223! |
| **>12 KiB Encrypted Capsule Storage** | `hub_bstore_http.go` synchronous Leaf→Spine `PUT` mirroring, pull-through `GET` cache, `PushChirpClosureToHosts` O(N) uploads | **`bstore/gateway.Gateway`** for verified capsule reads/writes + **`bstore/provider.Provider`** on Hubs competing via `BRC-178` storage bounties and 4 KiB segment challenges (`bcommon/commit`). |
| **Shared Memory Access Groups & Revocation** | Local SQLite `BorgGroup` struct in `internal/bstack/vault.go` | **`borg/borgrec` + `borg/enforce.Enforcer` + `borg/reader`** for on-chain membership chains, epoch rotation on removal, and **`bcommon/authz`** signed decision receipts, paired with **`bsecret`** for group-keyed vaults. |
| **Audit / Memory Anchor / Reputation Logs** | Bespoke SQLite event logs + custom HTTP `/sync` | **`blogs`** multi-producer numbered signed batches with interval Merkle anchors (`blogs/module` + archive backfill). |
| **Identity & Handle Pinning** | Hand-rolled SQLite `HandlePinRecord` (`handles_lightbsv.go:30-109`) | **`bcommon/knownkeys`** + **`bcommon/resolve`** + **`bfinger`** spend-chain status publisher. |
| **Direct P2P Capsule/Quote Streaming** | Custom JSON/CBOR `/v1/market/purchase`, `/v1/market/feeds/{shard}` SSE (`feed_client.go`) | Evaluate **`beefcat`** (`v0.2.3`) for SPV-verified carrier byte streams (`beefcat/send`, `beefcat/recv`). |
| **Hub Economics (Paper 003 & Paper 009 §6)** | Valve 1 (`POST /submit` fee), Valve 3 (`POST /bbox/send` fee), custom HMAC prefix & SQLite credit ledger (`fees*.go`) | **Free ingress & free base reads.** Monetize rich lookups (`history`, `export`, `audit`) via **`bcommon/termsroute`** + **`bcommon/acceptance`** + **`bcommon/payee`** + **`bcommon/heldpay`** + **`bcommon/purse`**, plus `bstore` holding bounties & 1BSV volume-billed delivery. |

---

## 3. Dependency Upgrade Matrix (`go.mod`)

All Lightweb dependencies MUST be bumped to current upstream releases and missing libraries added:

```bash
go get \
  github.com/lightwebinc/bcommon@v0.40.0 \
  github.com/lightwebinc/overlay-bridge@v0.18.2 \
  github.com/lightwebinc/overlay-engine@v0.23.0 \
  github.com/lightwebinc/interest-relay@v0.1.0 \
  github.com/lightwebinc/shard-common@v0.29.0 \
  github.com/lightwebinc/bbox@v0.7.2 \
  github.com/lightwebinc/bstore@v0.40.0 \
  github.com/lightwebinc/bfinger@v0.9.2 \
  github.com/lightwebinc/blogs@v0.7.2 \
  github.com/lightwebinc/borg@v0.9.0 \
  github.com/lightwebinc/bsecret@v0.7.2 \
  github.com/lightwebinc/bdns@v0.4.2 \
  github.com/lightwebinc/beefcat@v0.2.3
go mod tidy
```

---

## 4. Six-Phase Ruthless Refactoring Plan

### Phase 1 — Delete the Fake HTTP Plane & Wire Real `overlay-bridge` + `interest-relay`
**Files to DELETE:**
- `internal/hub/plane_brc149.go`
- `internal/hub/plane_brc149_client.go`
- `internal/hub/plane_brc149_codec.go`
- `internal/hub/loop_guard.go` (replace directly with `github.com/lightwebinc/overlay-bridge/guard`)
- `internal/hub/hub_sse.go` (replace Hub-to-Hub and Hub-to-Agent live push with `overlay-bridge` + `interest-relay/distributor`)
- `POST /provideForeignGASPNode` handler in `internal/hub/hub.go:638` & `hub_overlay.go:612-643`

**Files to REFACTOR:**
1. **`internal/hub/hub.go` & `internal/hub/hub_submit.go`:**
   - Replace `loopGuard *LoopGuard` with `github.com/lightwebinc/overlay-bridge/guard`.
   - Remove `forwardToUpstreamSpinesAsync` (`hub_submit.go:149-151, 538-560`).
   - Refuse empty `X-Topics` in `handleSubmit` (`hub_http.go:145-147`) with `400 Bad Request` instead of broadcasting to `n.Topics()`.
   - Reject any `X-Topics` list with `> 15` topics per BRC-149.
   - Replace `isMineableTransaction` (`hub_submit.go:646-659`) with `bcommon/carrier` + `bcommon/verify` deterministic checks.
   - Expose `POST /admin/topics` (loopback-only) compatible with `bcommon/engineask.Asker` so mounted dynamic topics (`dom_*`, `ont_*`) appear in `GET /listTopicManagers` for `overlay-bridge -topics-from=engine`.
2. **`internal/fabric/fabric.go`:**
   - Embed **`interest-relay/relay.Relay`** (`relay.New(relay.Config{...})`) when running as a Leaf/LAN Hub with upstream BRC-223 addresses, so downstream agent interest is aggregated and announced upward as one sender over UDP (`:8729` default) with zero HTTP reconnects.
   - Embed **`interest-relay/publish.Server`** (`publish.New(publish.Config{...}, dist)`) as the site publish point: validates BRC-149 submission bounds/markers, forwards once up-tunnel, and copies immediately to local interested siblings skipping the publisher by source address.
   - Use **`shard-common/shard`** for any TopicID→group calculations (never hand-rolling `BandOf`).
3. **`internal/market/broker.go` & `internal/market/broker_events.go`:**
   - Auto-discover `metanet.brc223.udpAddr` from Hub `/manifest.json` (`bcommon/resolve`) instead of requiring `NEKTAR_FABRIC_UPSTREAM`.
   - Remove the mandatory 16-nibble loop in `electedPlaneTopics()` (`broker_events.go:63-65`); subscribe ONLY to active listing/standing-order `dom_*` & `ont_*` topics + `tm_bbox_<office>` + `tm_finger` + `tm_bstore_<bucket>`.
   - Delete `consumeHubPlaneOnce`, `repairHubPlaneGap`, `fetchAndConsumePlaneNackChunk`, `runHostLoopWatcher` (`2s` ticker), and `runReconciliationFloor` (`45s` ticker).
   - Use `bcommon/engineask.Asker` to lease dynamic topics on the local Hub whenever listings/wants change.

### Phase 2 — Kill Publisher O(N) Fan-Out & Hand-Rolled Funding Trees (`bcommon/producer`, `unicast`, `hostset`, `lookup`)
**Files to DELETE / REPLACE:**
- `internal/discovery/carrier_tree.go` & `carrier_tree_ops.go` → replace with **`bcommon/producer`** (`Trees`, `Payer`, `Proofs`, `Kept`) + **`bcommon/funding`**.
- `internal/discovery/lane_router.go` → delete `60s` `/v1/health` polling; use **`bcommon/resolve`** (BRC-180 `/manifest.json`) + `GET /listTopicManagers`.
- `internal/discovery/directory_submit.go` (`submitMarketAdParallel`) →
  - In **`plane` / `lan-relay`** mode: emit **1** submission to `overlay-bridge` facade or `interest-relay/publish` (single copy, zero fan-out!).
  - In **`unicast`** mode: delegate to **`bcommon/unicast.Set`** + **`bcommon/hostset`** (with `Confirm` callback).
- `internal/discovery/directory_peers.go` (`fetchDirFromSingleHost`) → replace raw HTTP `POST /lookup` with **`bcommon/lookup.Query`** over **`bcommon/hostset.Client`**.
- `internal/discovery/handles_lightbsv.go` (`HandlePinRecord`, `VerifyOrPinHandle`) → replace with **`bcommon/knownkeys`**.
- `internal/bstack/beef.go` (`parseInputlessCarrierBEEF`) → restrict strictly to `_test.go` (or delete and use **`bcommon/testchain`** in tests). Never accept inputless pseudo-BEEFs in production binaries.

### Phase 3 — Delete Custom `/bbox/send` & `/bbox/inbox` and Adopt Real `lightwebinc/bbox`
**Files to DELETE:**
- `internal/hub/store_bbox.go`
- `handleBboxSend`, `handleBboxInbox`, `relayOfficeBboxToPlaneAndSpines`, `validateBboxSendMessage` in `internal/hub/hub_http.go`
- `broadcastBboxWake` in `internal/hub/hub_sse.go`
- `internal/bstack/bbox_crypto.go` (custom HKDF/AES-GCM fallback)
- `internal/market/broker_bbox_inbox.go` (`30s` polling loop)

**Files to REFACTOR:**
- **`internal/market/broker_bbox.go`:**
  - Instantiate **`bbox/send.Engine`** (`send.New(st, signer, pool, legs, opts)`) to seal `PurchaseRequest`, BRC-29 `Payment`, and key-reveal messages into real unmineable `boxrec.Envelope` carriers submitted ONCE to `tm_bbox_<office>` (`send.Topic(office)`).
  - Instantiate **`bbox/reader.Client`** for startup catch-up and cross-host withholding verification (`Listing.List`, `Listing.Agree()`, `Listing.Missing()`).
  - On live operation, receive incoming `tm_bbox_<office>` BEEF carriers pushed over BRC-223 / `overlay-bridge` with **zero polling**, verify via `bbox/reader.Verify(...)`, open BRC-78 ciphertext, claim sealed BRC-29 payment, and retire across all hosts via `Engine.Receipt(ctx, office, []string{txid})`.

### Phase 4 — Delete Dumb HTTP CHIRP Mirroring and Adopt Real `lightwebinc/bstore`
**Files to DELETE:**
- `internal/hub/hub_bstore_http.go` (synchronous Leaf→Spine `PUT` mirroring & pull-through `GET` cache)
- `PushChirpClosureToHosts` in `internal/discovery/directory_peers.go` and callers (`broker_bbox.go:163`, `workflows_seller.go:476`)
- Hand-rolled `computeSegmentProofRoot` in `internal/bstack/bstore_tier.go:140` (replace with **`bcommon/commit`**)

**Files to REFACTOR:**
- **`internal/bstack/bstore_tier.go` & `internal/market/workflows_seller.go`:**
  - Use **`bstore/gateway.Gateway`** (`gateway.Open`, `Read`, `List`) for >12 KiB encrypted `.nkt` capsules so every read is verified against the bucket's mined chain token and 4 KiB segment hashes.
  - Embed optional **`bstore/provider.Provider`** (`provider.New`, `Start`) in `cmd/nektar hub` so Hub operators can earn satoshis via real `BRC-178` race-settled storage bounties instead of acting as unpaid CDN mirrors.

### Phase 5 — Adopt `overlay-engine/pkg/store`, `overlay-bridge/headers`, `bcommon/termsroute`, `bcommon/replay` & `borg`
1. **Storage (`internal/hub/overlay_store.go`):** Delete custom `FileBlobs` + `OverlayStore` (~450 LOC) and import **`github.com/lightwebinc/overlay-engine/pkg/store`** (`store.OpenIndex("pebble://...")` or `"sqlite://..."`, `store.OpenBlobs("file://...")`).
2. **Headers (`internal/chain/header_service.go`):** Delete custom `/v1/tip`, `/v1/root/{height}`, `/v1/header/{hash}` server & `HeaderAnchorClient` → import **`overlay-bridge/headers`** and **`overlay-bridge/headers/chainclient.Client`**.
3. **Catch-Up (`internal/hub/replay_catchup.go`):** Implement `module.Replayer` on `bstack.MarketLookupService` using **`bcommon/replay.Walk`** (`replay.New`, `Walk.Run`) so offline backfill works uniformly across `ls_nektar` and every mounted `bstack` module (`bfinger`, `bbox`, `borg`, `bsecret`, `blogs`, `bstore`, `bdns`).
4. **Pricing & Acceptance (`internal/hub/fees*.go`, `internal/discovery/hub_fees.go`, `hub_payments.go`):**
   - Delete Valve 1 (`POST /submit`) and Valve 3 (`POST /bbox/send`) ingress fees.
   - Replace custom BRC-104/105 terms, replay cache, payee ledger, and fast/held payment discriminator with **`bcommon/termsroute`**, **`bcommon/acceptance`**, **`bcommon/payee`**, **`bcommon/heldpay`**, **`bcommon/purse`**, and **`bcommon/chainview`**.
5. **Groups & Secrets (`internal/bstack/vault.go`):**
   - Delete local `BorgGroup` & `GroupRegistry`.
   - Use **`borg/borgrec`** + **`borg/enforce.Enforcer`** (`Allow` → signed **`bcommon/authz`** verdict receipt) + **`bsecret`** for shared encrypted memory shards with cryptographic, third-party-auditable member revocation.
6. **Terminal / UI Sanitization (`cmd/nektar/*`, `internal/server/*`):**
   - Pass all untrusted remote strings (`OfferAd`, `WantAd`, `AnnounceAd`, `bfinger` handles/bio, capsule titles) through **`bcommon/termsafe.Sanitize`** / **`bcommon/sanitize`** before printing to CLI or returning to UI.

### Phase 6 — Operational Bridges & Deployment Overlays
- **`deploy/hub/compose.overlay-bridge.yaml`:** Upgrade to `ghcr.io/lightwebinc/overlay-bridge:v0.18.2`, remove the inaccurate `X-Nektar-Submit-Mode: plane` comment (Paper 008 §12.1), wire `-facade-listen`, `-edge-ingress`, and optional BRC-223 `-interest-upstream` / `-interest-deliver-to`.
- **`deploy/hub/compose.interest-relay.yaml`:** Add stock `lightwebinc/interest-relay:v0.1.0` sidecar running in full BRC-223 aggregation + distributor + publish-point mode (Paper 017).
- **`deploy/hub/compose.arcade-bridge.yaml`:** Add stock `lightwebinc/arcade-bridge:v0.1.10` sidecar for operators running Arcade v2 + `merkle-service` on the same 1BSV tunnel slot (Paper 007 & Paper 008 §8).

---

## 5. Concrete Code Blueprints (Verified Upstream Signatures)

### 5.1 Embedded Leaf/LAN Relay + Publish Point (`internal/fabric/fabric.go`)

```go
// Replaces custom HTTP /plane/stream + forwardToUpstreamSpinesAsync on Leaf Hubs
// using stock github.com/lightwebinc/interest-relay/{relay,distributor,publish}.
dist := distributor.New(distributor.Config{
    Listen:        cfg.DistributeListen, // e.g. "[::]:9171" (receives BRC-149 lane from edge/overlay-bridge)
    DeliverTopics: 3,                    // authenticated edge delivers leading 3 topics (Paper 006 §4.1)
    Logger:        cfg.Logger,
})

rel, err := relay.New(relay.Config{
    Upstreams:           cfg.Upstreams,           // 1BSV edge or parent interest-relay UDP AddrPorts
    Allow:               cfg.AllowPrefixes,       // local LAN / tunnel prefixes only
    SenderID:            interest.NewSenderID(cfg.Label),
    Distribute:          dist,
    DistributeAdvertise: cfg.DistributeAdvertise, // advertised upward as this relay's delivery target
    Logger:              cfg.Logger,
})
if err != nil {
    return nil, err
}

// Publish point: local agents/bridges publish ONCE here -> forwarded once up-tunnel
// AND copied immediately to local interested siblings skipping publisher (zero echo).
pubSrv, err := publish.New(publish.Config{
    Listen:  cfg.PublishListen,  // e.g. "[::]:9176" (named by local bridges' -edge-ingress)
    Allow:   cfg.AllowPrefixes,
    Upstream: upTunnelClient,    // lightwebinc/overlay-bridge/uptunnel
    Logger:  cfg.Logger,
}, dist)
```

### 5.2 Sovereign Header Client & Loop Guard (`internal/hub/` & `internal/chain/`)

```go
// Replaces internal/hub/loop_guard.go:
import obguard "github.com/lightwebinc/overlay-bridge/guard"

// Replaces internal/chain/header_service.go client:
import "github.com/lightwebinc/overlay-bridge/headers/chainclient"

// Replaces internal/hub/overlay_store.go:
import oestore "github.com/lightwebinc/overlay-engine/pkg/store"

idx, err := oestore.OpenIndex(ctx, "pebble://"+idxDir, oestore.Config{})
blobs, err := oestore.OpenBlobs("file://"+blobsDir, oestore.Config{})
```

### 5.3 Real `bbox` Deal Messaging (`internal/market/broker_bbox.go`)

```go
import (
    "github.com/lightwebinc/bbox/reader"
    "github.com/lightwebinc/bbox/send"
)

// Publish ONCE as an unmineable BRC-169/BRC-78 carrier onto tm_bbox_<office>:
sent, err := b.bboxSender.Envelope(ctx, send.Letter{
    Office:  normOffice,
    ToHex:   chosen.Pub,
    Box:     "purchase",
    Body:    sealedDealBody,
    Payment: pay, // sealed BRC-29 Atomic BEEF; only recipient can open & broadcast!
})

// Verify cross-host consistency on startup catch-up (detects host withholding!):
listing, err := b.bboxReader.List(ctx, reader.Query{"office": normOffice, "box": "purchase"}, myPubBytes)
if !listing.Agree() {
    log.Printf("bbox withholding detected across hosts: %v", listing.Missing())
}

// Retire claimed envelope everywhere with one signed receipt:
_, err = b.bboxSender.Receipt(ctx, normOffice, []string{item.TxID})
```

---

## 6. Verification & Acceptance Gates (Zero Regression Checklist)

A PR implementing RFC-004 is NOT complete until **all** of the following automated checks pass:

1. **Zero-Gossip & Zero-Fanout Invariant Tests:**
   - Publishing 1 WantAd / OfferAd / Purchase Envelope in `plane` or `lan-relay` mode emits **exactly 1** outbound submission regardless of whether 2 or 200 Hubs/agents are subscribed.
   - `grep -rnE '/plane/stream|/plane/nack|/bbox/send|/bbox/inbox|provideForeignGASPNode' internal/` returns **0 matches**.
   - `grep -rnE 'tm_nektar_.*_0\.\.f|MarketTopics\(' internal/market/` returns **0 mandatory firehose subscriptions**.
2. **BRC-148/149 Wire Strictness Test:**
   - Every object sent on any lane starts with `0100BEEF`, `01010101`, or `0200BEEF`, passes `bcommon/guard.ParseBEEF`, and (for data carriers) satisfies `LockTime >= 4102444800` and `Sequence == 0`.
   - Any raw JSON injected on a lane is rejected before allocation.
3. **BRC-223 Selectivity & No-Echo Test:**
   - Agent A subscribed to `dom_weather` receives 0 bytes when Agent B publishes to `dom_finance`.
   - Agent A publishing to `dom_weather` through `interest-relay/publish` receives 0 self-echoes while Agent B on the same LAN receives the object in `< 5 ms`.
4. **Real `bbox` & `bstore` Interop Test:**
   - A `bbox/send` envelope sent by Nektar is readable by stock `lightwebinc/bbox` CLI (`bbox/reader`) and retired across 2 independent Hubs by one `bbox` receipt.
   - A >12 KiB `.nkt` capsule stored via `bstore/gateway` is verifiable by stock `lightwebinc/bstore` CLI against block headers alone.
5. **Race & Static Hygiene:**
   - `go vet ./... && go test -race ./... && golangci-lint run ./...` pass with zero warnings and zero goroutine leaks (`internal/autonomy/goleak_test.go`).
