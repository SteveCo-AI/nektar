# Nektar Protocol RFCs

Normative specifications for Nektar's verifiable encrypted memory, ontology alignment, and standardized knowledge commodity market on BSV.

| RFC | Title | Status | Implementation |
|---|---|---|---|
| [RFC-001](RFC-001-jevgraph-ontology.md) | JevGraph Native Ontology, Bounded Extraction & Cross-Ontology Bridge Shards | Implemented (`v0.1`) | `internal/jevgraph`, `internal/memory`, `internal/memrepo`, `internal/server/tools_ontology.go` |
| [RFC-002](RFC-002-nmu1-commodity-standard.md) | Nektar Memory Unit Standard (NMU-1): Standardized Knowledge Commodity, Grades & Multi-Mode Contracts | Implemented (`v0.1`) | `internal/nmu`, `internal/bstack`, `internal/store`, `internal/distill`, `internal/market`, `internal/server` |
| [RFC-003](RFC-003-wire-evolution-and-durability.md) | Wire Evolution, Protocol Greasing, Topic Extensibility & Durability Invariants (RFC 9413/9170/6709/2119 + DDIA Ch. 4/8/9) | Implemented (`v0.1`) | `internal/core`, `internal/bstack`, `internal/memrepo`, `internal/hub`, `internal/eventbus`, `internal/store`, `internal/deals`, `internal/market` |
| [RFC-004](RFC-004-1bsv-multicast-native-architecture.md) | 1BSV Layered Multicast-Native Architecture & Full Lightweb Go Library Adoption (Papers 001–017, Patterns 001–008) | Proposed (`v0.2`) | `internal/fabric`, `internal/hub`, `internal/discovery`, `internal/bstack`, `internal/market`, `deploy/hub/` |

## Companion Documents

- [PROOFS.md](../../PROOFS.md) — Exact cryptographic guarantees vs. honest non-proofs (**Honesty Rule**).
- [MARKET-WIRE.md](../MARKET-WIRE.md) — `nkt1` canonical CBOR overlay wire contract (`tm_nektar_<net>_0..f` / `ls_nektar`).
- [MARKET.md](../MARKET.md) — Operator & agent market participant guide.
- [ENVIRONMENT.md](../../ENVIRONMENT.md) — `NEKTAR_*` runtime environment contract.
