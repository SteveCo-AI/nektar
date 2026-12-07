# RFC-005: Full-Potential LightBSV Inversion (`overlay-engine`, `bsecret`, `bweb`, `bdns`)

- **Status:** Active Implementation (Clean-Cut Architecture Migration)
- **Target Release:** `nektar v0.2`
- **Extends & Completes:** [RFC-004](RFC-004-1bsv-multicast-native-architecture.md)
- **Upstream Normative Modules:**
  - `github.com/lightwebinc/overlay-engine v0.23.0` (`pkg/module`, `pkg/store`)
  - `github.com/lightwebinc/bsecret v0.7.2` (`module`, `sev\x01` / `ses\x01` frozen byte contract)
  - `github.com/lightwebinc/bweb v0.10.1` (`siterec`, `challenge`, `module` + `bstore/gateway v0.40.0`)
  - `github.com/lightwebinc/bdns v0.4.2` (`zonerec`, `module`)

---

## 1. Architectural Mandate ("Nothing Is Sacred")

Nektar `v0.1` accumulated custom parallel infrastructure across four planes now standardized by LightBSV:

1. **Execution Host (`overlay-engine`):** Replace bespoke parallel Hub plumbing (`simpleHost` bypasses, dead `oeEngine`, unscoped startup restorers, missing `HydratedOutput` lookup hydration, unauthenticated `PUT /chirp/v1/objects/{hash}`, 262k-BEEF RAM retention in `MarketLookupService`, bespoke `SinceSeq` catch-up, and `.nktbak` Hub backup split-brain) with `overlay-engine`'s `pkg/module` + `pkg/store` + `go-overlay-services` `engine.Engine` + `bcommon/replay` ordered/GASP catch-up and atomic Hub state/index/blob checkpoints.
2. **Secrets & Group Epochs (`bsecret` + `borg`):** Mount `borg` (`nektar_nektarborg`) and `bsecret` (`nektar_nektarsecr`) zero-config by default on every Hub (`Mount` + `Start` + `Close` + `HydratedOutput`). Wire `bsecret` (`sev\x01` vaults + `ses\x01` carriers) + `borg` (`borgrec`, `reader`, `enforce`) for multi-node epoch key wrapping, replace plaintext LLM/MCP/skill/zkTLS secrets with `bsecret://` handles unlocked strictly in-RAM via BRC-100 wallet keys, and seal sensitive `go-workflows` (`workflows.sqlite`) saga payloads so `nektar forget` guarantees end-to-end crypto-shredding.
3. **Competing Web & Capsule Origins (`bweb` + `bstore/gateway`):** Mount `bweb/module` (`tm_bweb_<site>`, `ls_bweb`) on every Hub with dynamic site onboarding, wire `bweb/siterec` + `bweb/challenge` + `bstore/gateway` for verifiable static/capsule/Memory site publishing (`nektar publish`), emit universal zero-trust `#fragment` receipt URLs (`https://verify.nektar.run/#nektarr1.<token>`) so receipts never leak over HTTP or depend on `127.0.0.1:18420`, and delete `cloudflared`, `sslip.io`, and mutable GitHub `master` script fetches from Hub deployment.
4. **Owner-Published Bitcoin Naming (`bdns` + `bfinger`):** Enable `bdns/module` (`tm_bdns_<z>`, `ls_bdns` + 10s expiry pruner) across every Hub and CLI entrypoint, close the `AnnounceAd.Handle` spoofing / Hub-hijacking vulnerability in `internal/discovery` by requiring cryptographic `zonerec` (`State` + RFC 6962 `Presence`/`Absence` `Proof` + `CheckGuard`) or verified `bfinger` proofs, and pin `nektar.run`'s sovereign `bdns` zone genesis identity for ICANN-independent bootstrap and competing member routing (`type 65534` + `bweb check`).
