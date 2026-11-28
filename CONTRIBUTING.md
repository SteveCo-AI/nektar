# Contributing to Nektar

Bugs, market-flow improvements, LightBSV overlay-hub work, Rúnar covenants, and docs are all welcome.

## Ground Rules

- **Go 1.27 single-binary core (zero CGO, zero external sidecars):**
  - `go vet ./...` and `go test -race ./...` must be green before pushing.
  - `CGO_ENABLED=0 go build -o nektar ./cmd/nektar` must compile cleanly.
  - If you modify Rúnar covenants in `contracts/src/*.runar.go`, recompile (`cd contracts && CGO_ENABLED=0 go run ./cmd/compile`) and ensure `contracts/artifacts/` matches `internal/contracts/artifacts/` byte-for-byte.
  - If you modify the embedded Svelte 5 UI in `ui/`, run `cd ui && npm install && npm run build` and sync `ui/dist/` to `internal/server/ui_dist/`.
- **Architectural fitness invariants (enforced in CI):**
  - Raw `ec.PrivateKey` custody stays inside `internal/wallet` (and approved signing/protocol packages).
  - Outbound HTTP in `discovery`, `hub`, `market`, and `backup` must use SSRF-safe `core.SafeHTTPClientForNetwork` (never `http.DefaultClient`).
  - Never silently discard (`_ =`) errors on durable state, wallet, anchor, or obligation mutations.
- **Honesty rule:** every proof establishes *recorded + unaltered + derivable* — never that a memory's content is true. Never emit a receipt footer for an ungrounded answer.

## Areas Where Contributions Matter Most

- Embedded LightBSV Overlay Hub (`internal/hub`, BRC-223 topics, `ls_nektar`, GASP sync)
- Atomic BRC-29 + BRC-369 knowledge market & durable `go-workflows` sagas (`internal/market`, `internal/deals`)
- Rúnar Bitcoin Script covenants & offline SPV verification (`contracts/`, `internal/contracts`)
- Memory Repo Git/CHIRP `.nkt` capsules & Mangle/Cedar reasoning (`internal/memrepo`, `internal/reasoning`, `internal/policy`)
- Live network smoke coverage (regtest / testnet)
