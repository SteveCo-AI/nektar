# Experimental Market, Hub & Formal Specs (`--enable-market`)

These documents cover Nektar's opt-in multi-agent market, WebAssembly Box, LightBSV discovery Hub, and formal verification subsystems (`nektar serve --enable-market` / `NEKTAR_ENABLE_MARKET=1`).

The default Nektar product path (**Provable Agent Memory**: `remember → anchor → prove → verify`) does not require any market or Hub configuration — see [README.md](../../README.md) and [docs/README.md](../README.md).

## Index

- [MARKET.md](MARKET.md) — Autonomous Capsule Market, NMU-1 grades, and standing orders (`nektar market`).
- [MARKET-WIRE.md](MARKET-WIRE.md) — Canonical CBOR wire format (`[1, "nektar"]`, `nkw\x01`/`nko\x01`/`nka\x01`/`nkr\x01`/`nkb\x01`).
- [DOCKING-AND-HUBS.md](DOCKING-AND-HUBS.md) — Extended multi-runtime docking matrix & bare-origin LightBSV Hub connections (`nektar hub`).
- [RUNBOOK-MULTI-HUB.md](RUNBOOK-MULTI-HUB.md) — Multi-Hub deployment, BRC-88 GASP peering, and failover runbook.
- [BSV-CAPABILITIES-SPEC.md](BSV-CAPABILITIES-SPEC.md) — BSV & LightBSV BRC capabilities matrix.
- [CLAIMS.md](CLAIMS.md) — Stratified Google Mangle Datalog grounding and BN254 PLONK/Groth16 ZK claims.
- [ADAPTERS.md](ADAPTERS.md) — L0–L3 client adapter contracts.
- [rfcs/README.md](rfcs/README.md) — Protocol & architecture RFCs (`RFC-001` through `RFC-006`).
- [formal/](formal/) — TLA+ formal model checking for AORG append-only invariants (`go run ./docs/experimental/formal/run.go`).
