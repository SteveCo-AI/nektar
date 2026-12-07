# RFC-006: Complete LightBSV Stack Cutover (Zero Legacy, Zero GORM, Zero Fallbacks)

- **Status:** Accepted & Active (`v0.2`)
- **Builds On:** [RFC-004](RFC-004-1bsv-multicast-native-architecture.md), [RFC-005](RFC-005-four-pillars-lightbsv-inversion.md)
- **Target:** Eliminate the remaining 9 bespoke Nektar subsystems duplicating `github.com/lightwebinc/*` with zero legacy fallbacks, zero GORM/ORM transitive dependencies, and 100% cross-platform zero-CGO compilation (Linux, macOS, Windows).

## 1. Cutover Scope (All 9 Subsystems)

1. **Wallet Engine (`internal/wallet`) → `bcommon/bwallet` + `bcommon/purse` + `bcommon/mint` + `bcommon/publish` + `bcommon/funding` + `bcommon/chainview`:**
   - Purge `github.com/bsv-blockchain/go-wallet-toolbox`, `gorm.io/gorm`, `gorm.io/driver/*`, `wdk.Services` (`services*.go`), GORM schema shims (`schema.go`), and the duplicate Pebble `FastLanePool` (`fastlane.go`).
   - Run a single zero-GORM pure-Go BRC-100 engine built over `bcommon/bwallet` (`Embedded`, `Pool`, `Signer`), `bcommon/purse` (`Remittance`, `Unmined`), `bcommon/mint` (`Payment`, `Many`, `FundingTree`, `Transition`), `bcommon/funding` (`BEEF`, `KeepBEEF`, `Rebuild`, `BumpHex`), `bcommon/publish`, and `bcommon/chainview`, plus a compact pure-Go SQLite action/output journal for post-Chronicle Rúnar covenant `CreateAction`/`SignAction` and `:3321` BSV Desktop client mode.
2. **Overlay Hub Admission & Catch-Up (`internal/hub`) → `go-overlay-services` (`n.oeEngine`) + `bcommon/replay`:**
   - Implement `bcommon/module.Replayer` on `bstack.MarketLookupService` (`ls_nektar`) so `ReplayModulesFromPeer` replays `tm_nektar_*` uniformly alongside `ls_borg`, `ls_bsecret`, and `ls_bstore`.
   - Route Hub admission and storage cleanly through `n.oeEngine` + `overlay-engine/pkg/module` and retire legacy `GET /sync` cursor catch-up and `store_fast.go` event duplication.
3. **Hub Monetization & Paywalls (`internal/hub/fees*.go`, `internal/server/http_auth.go`) → Free Ingress + `bcommon/termsroute` + `acceptance` + `payee` + `heldpay` + `payeecmd`:**
   - Enforce 1BSV's "Free at the Edge" invariant: delete ingress fees (`SubmitWantSats`, `SubmitOfferSats`, `SubmitAnnounceSats`, `BboxSendSats`) and delete the custom SQLite milli-satoshi credit ledger (`store_fees.go`, `/v1/credits/*`).
   - Gate priced lookups and paid routes with `bcommon/termsroute` (`TermsDocument`, `HandshakeBudget`, `SeenRequests`, `Ledger`, `Gate`), `bcommon/acceptance`, `bcommon/payee.Book`, `bcommon/payeecmd`, and client-side `bcommon/heldpay.Tap`.
4. **Carrier Funding Trees (`internal/discovery`, `internal/market`) → `bcommon/producer.Trees` + `bcommon/funding.Tree`:**
   - Delete custom 4-stripe `CarrierTreeManager` (`carrier_tree.go`, `carrier_tree_ops.go`) and custom `allocateBboxFundingSlot`, unifying PushDrop carrier postage across market ads, `bbox`, `blogs`, `bfinger`, and `beefcat` on `bcommon/producer.Trees` + `bcommon/funding.Tree`.
5. **Anchored Audit Streams (`internal/bstack/blogs_stream.go`, `internal/core/spendguard.go`, `internal/market/audit_shards.go`) → `lightwebinc/blogs` (`v0.7.2`):**
   - Implement frozen-spec `blogs` v1 batch (`blb\x01`) and interval anchor (`bla\x01`) producers/verifiers over `tm_log_<name>_<suffix>` / `ls_log` (`blogs/module` mounted by default on every Hub), replacing custom `__deals__`/`__policies__` shards and local-only `spend-guard` logs with RFC 6962 interval-anchored `blogs` streams.
6. **Counterparty Envelopes (`internal/bstack`, `internal/market`) → Pure `bbox` (`boxrec` + `reader.Client` + Receipt Retirement):**
   - Delete custom v2 ECDH+HKDF `BboxSealedBody` (`internal/bstack/bbox_crypto.go`) with zero legacy fallback; use strict `boxrec.SealEnvelope`/`boxrec.Open`, sealed BRC-29 payment members, `boxrec.Receipt` retirement across hosts, and `bbox/reader.Client` (`Listing.Agree()`) withholding detection.
7. **Organizations & Authorization (`internal/bstack/vault*.go`, `internal/memory`, `internal/server`) → Pure `borg` + `bcommon/authz`:**
   - Remove unverified live-network local `BorgGroup` fallbacks, wire `BindBorgHall` + `borgrec` roll/group/grant records + `borg/enforce.Enforcer` into `memory` and `server` (`borgGroup` tool & HTTP), and emit `bcommon/authz.Signed` decision receipts.
8. **Agent & Hub Discovery (`internal/discovery`) → `bfinger` (`bfr\x01` on `tm_finger`/`ls_finger`) + `bcommon/resolve` + Pure `bcommon/knownkeys`:**
   - Delete dual-written `HandlePinRecord` in `handles_lightbsv.go` (single source of truth: `bcommon/knownkeys`), delete 60s `/v1/health` polling in `lane_router.go` in favor of `bcommon/resolve.FetchManifest` + `/listTopicManagers`, and publish/verify frozen-spec `bfinger` v1 (`bfr\x01`) records on `tm_finger`/`ls_finger`.
9. **Storage, Backups, Streams, Headers, Clock & Dashboard (`internal/bstack`, `internal/backup`, `internal/market`, `internal/chain`, `internal/autonomy`, `internal/server`):**
   - Unify CHIRP/object storage on `bstore/backend.Native`, replace the 517-LOC custom AWS SigV4 XML S3 client in `internal/backup/sink.go` with `BstoreSink` (`bstore` content-addressed verified backup objects), integrate `github.com/lightwebinc/beefcat` (`v0.2.3`: `beefcat/wire` + `beefcat/recv`) SPV carrier streams, serve headers via `overlay-bridge/headers.API`, drop Cloudflare/Google SNTP (`DefaultNTPServers`) in `watchdog.go` in favor of witnessed BSV PoW `MedianTimePast`, and auto-register/serve `ui_dist` through `BwebRegistry` (`Bweb-Site` / `Bweb-Root` / `ETag`).
