# Nektar Technical Documentation (MECE Index)

> **Looking for the 5-minute user docs?** Start at **[https://nektar.run/docs/](https://nektar.run/docs/)** (6 simple pages: Start Here · Memories · WASM Boxes · Capsules · Dock · Mainnet & Hubs) or **[site/llms.txt](../site/llms.txt)** for AI agents.

This directory holds Nektar's deep engineering specifications, organized cleanly by **Diátaxis** quadrant so every topic has one authoritative home.

---

## 1. Setup & Client Manuals (How-To)
- [MANUAL-CLAUDE-CODE.md](MANUAL-CLAUDE-CODE.md) — Claude Code MCP + zero-Node lifecycle hooks.
- [MANUAL-CODEX.md](MANUAL-CODEX.md) — OpenAI Codex CLI + L0 transparent proxy.
- [MANUAL-HERMES.md](MANUAL-HERMES.md) — Hermes Agent & OpenClaw embedded memory plugins.
- [DOCKING-AND-HUBS.md](DOCKING-AND-HUBS.md) — Multi-runtime docking matrix (`nektar dock`) & Hub connections.
- [ADVANCED-INSTALL.md](ADVANCED-INSTALL.md) — Source builds, checksums, and non-standard environments.
- [DEMO.md](DEMO.md) — Local end-to-end walkthrough scripts.

## 2. Operations & Networks (How-To / Ops)
- [JOIN-TESTNET.md](JOIN-TESTNET.md) — Testnet onboarding & faucet workflow.
- [JOIN-MAINNET.md](JOIN-MAINNET.md) — Mainnet operator requirements, PoW header witnesses & custody.
- [MAINNET-CANARY.md](MAINNET-CANARY.md) — Small-sats canary checklist.
- [OPERATIONS.md](OPERATIONS.md) — Monitoring, metrics, backups (`NKTBAK02`), and incident response.
- [COLD-START.md](COLD-START.md) — Bootstrapping fresh nodes and Hubs cleanly.
- [ENVIRONMENT.md](ENVIRONMENT.md) — Complete environment variable reference.
- [../deploy/confidential-vm/README.md](../deploy/confidential-vm/README.md) — Reproducible AMD SEV-SNP Confidential VM builder (`allowedMeasurementsHex`) for Mode 3 WASM Boxes.

## 3. Architecture, Security & Proofs (Explanation)
- [ARCHITECTURE.md](ARCHITECTURE.md) — System topology, pure-Go package boundaries, and storage engines.
- [PROOFS.md](PROOFS.md) — Exact boundaries of what each receipt and SPV proof establishes (and does not).
- [CLAIMS.md](CLAIMS.md) — Grounded answers, Mangle Datalog, and BN254 ZK claims.
- [THREAT-MODEL.md](THREAT-MODEL.md) — Adversary model, spend guardrails, and cryptographic mitigations.
- [PAPER-COMPLIANCE.md](PAPER-COMPLIANCE.md) — Alignment with `arXiv:2506.13246`.
- [SOVEREIGN-INTERNET-VS-AGENTIC-WALLETS.md](SOVEREIGN-INTERNET-VS-AGENTIC-WALLETS.md) — Design rationale & LightBSV principles.
- [RESEARCH.md](RESEARCH.md) — Background research notes.

## 4. Protocols, Wire Formats & Formal Specs (Reference)
- [MARKET.md](MARKET.md) — Autonomous Capsule Market, NMU-1 grades, and standing orders.
- [MARKET-WIRE.md](MARKET-WIRE.md) — Canonical CBOR wire format (`[1, "nektar"]`, `nkw\x01`/`nko\x01`/`nka\x01`/`nkr\x01`).
- [BSV-CAPABILITIES-SPEC.md](BSV-CAPABILITIES-SPEC.md) — BSV & LightBSV BRC capabilities matrix.
- [ADAPTERS.md](ADAPTERS.md) & [INTEGRATION.md](INTEGRATION.md) — Adapter contracts & HTTP/MCP/A2A integration reference.
- [DEVELOPER.md](DEVELOPER.md) — Contributor build, lint, and test workflow.
- [formal/AORG.tla](formal/AORG.tla) — TLA+ formal specification of bi-temporal AORG.
- [rfcs/README.md](rfcs/README.md) — Architectural RFCs (`RFC-001` through `RFC-006`).
