# Operations Guide — Nektar v0.1 (Pure-Go)

> **Honesty Rule:** Proofs establish **recorded, unaltered, and derivable by block time** — never that a memory's content is true, and model identity is *declared*, not zkML-proven.

---

## 1. Prerequisites & Build (Zero CGO, Single Binary)

- **Go 1.27+** (zero CGO required — pure-Go SQLite via `modernc.org/sqlite`)
- **Node.js 24+** *(only if rebuilding the embedded Svelte 5 Dashboard UI under `ui/`)*

```sh
# Build native static binary
go build -o nektar ./cmd/nektar

# Static cross-compile (Linux / Windows)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o nektar ./cmd/nektar
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o nektar.exe ./cmd/nektar

# Rebuild embedded Svelte 5 Dashboard UI (only when editing ui/)
cd ui && npm install && npm run build
# Sync ui/dist/ -> internal/server/ui_dist/ before rebuilding the Go binary
```

---

## 2. Running & Operating a Node

### Default Memory Mode vs. `--enable-market`

By default, `nektar serve` and `nektar up` start in **Memory mode**:
- Exposes the 5-tool `"memory"` MCP profile, REST API, and Memory Dashboard (`127.0.0.1:18430` on Testnet in `~/.nektar/test`; `127.0.0.1:18420` on Mainnet in `~/.nektar/main`).
- Runs a standalone 20-second debounced batch-anchor flusher (`NEKTAR_ANCHOR_CADENCE_SEC=20`).
- On 0-sat Testnet cold start, requests SPV-verified starter fuel from `NEKTAR_SPONSOR_URL` (`https://testnet.nektar.run/v1/faucet`), falling back cleanly to signed local memories if offline.
- Does **not** start background market brokers, Hub discovery, or trading policies unless `--enable-market` (`NEKTAR_ENABLE_MARKET=1`) is passed.

```sh
# Foreground daemon (systemd / Docker / local terminal):
nektar serve                                           # Testnet (:18430, ~/.nektar/test)
nektar serve --network main --confirm I_UNDERSTAND     # Mainnet (:18420, ~/.nektar/main)

# Detached background daemon + auto-dock:
nektar up                                              # Testnet background daemon
nektar up --mainnet --confirm I_UNDERSTAND             # Mainnet background daemon
nektar up --install-service                            # Install login autostart service

# Stop cleanly:
nektar down
nektar down --uninstall-service

# Opt into experimental Capsule Market, WASM Boxes & Hubs:
nektar serve --enable-market
nektar up --enable-market
```

### Custody & Funding Operations

- **Embedded BRC-100 SQLite wallet (default):** Stored inside `<dataDir>/wallet/wallet.sqlite`. Raw private keys never leave `internal/wallet`.
- **BSV Desktop / Metanet Desktop custody (`--wallet client`):** Delegates signing over loopback `http://127.0.0.1:3321`, verified against `GetNetwork == cfg.Network` and guarded by `SpendGuard` (refused on `memory`/`regtest`).
- **Common wallet commands:**
  ```sh
  nektar wallet status
  nektar wallet address --qr
  nektar wallet fund --from-desktop --sats 25000
  nektar wallet sync
  nektar wallet sweep --to <cold-bsv-address> --confirm I_UNDERSTAND
  ```

### Health, Metrics & Self-Diagnosis

```sh
nektar status                 # Identity pubkey, network, balance, memories, SpendGuard counters
nektar status --json
nektar doctor                 # Full [GREEN]/[AMBER]/[RED] pre-flight checks (shown in `nektar help --all`)
nektar doctor --mainnet --strict
```

HTTP observability & verification endpoints (`:18430` Testnet / `:18420` Mainnet):
- `GET /v1/health` (`/healthz`, `/readyz`) — Liveness & readiness probes
- `GET /v1/metrics` — Authenticated Prometheus metrics (`nektar_uptime_seconds`, `nektar_fragments_total`, `nektar_unsettled_anchors`, `nektar_fee_balance_sats`, `nektar_spend_guard_*`)
- `POST /v1/verify/bundle` & `GET /verify` — Standalone `.receipt.json` `AuditBundle` and `#nektarr1.*` verifier

---

## 3. Mainnet Go / No-Go Gate Checklist

Before running on real BSV Mainnet sats (`NEKTAR_NETWORK=main` + `NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND`), verify every gate below and complete the 5,000–10,000 sat walkthrough in [MAINNET-CANARY.md](MAINNET-CANARY.md):

| Gate | Command / Check | Pass Criterion |
|---|---|---|
| **Vet & tests** | `go vet ./... && go test -race -count=1 ./...` | All Go packages pass |
| **Mainnet safety gate** | `nektar doctor --mainnet --strict` (or `nektar check-mainnet`) | `NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND`, `>= 2` independent non-circular PoW header witnesses, settlement broadcaster, and SpendGuard caps active |
| **Fail-closed confirm** | `nektar serve --network main` *(without `--confirm`)* | Refuses to start before opening wallet or HTTP listener |
| **Custody & SpendGuard** | `NEKTAR_MAX_FEE_SATS_PER_TX=2000`, `NEKTAR_MAX_SPEND_SATS_PER_DAY=10000` | Enforced fail-closed before every broadcast; pin `NEKTAR_OPERATOR_PUBKEY` if running `--enable-market` |
| **Canary anchor & `.receipt.json`** | `nektar remember "..."` → `nektar prove "..." -o receipt.json` → wait 1 block → `nektar verify receipt.json` | Offline SPV verification passes against mined Mainnet block headers |
| **Backup & kill-switch drill** | `nektar ops backup now && nektar ops backup verify` + `~/.nektar/main/KILL` | Encrypted WAL-safe snapshot verifies and kill switch halts spending immediately |

---

## 4. Emergency Controls & Backup / Recovery

### Kill Switch

Immediately blocks automated spending and market activity:

```sh
# Filesystem sentinel (checked on boot & runtime):
touch ~/.nektar/KILL          # global emergency stop (honored by Testnet AND Mainnet)
touch ~/.nektar/main/KILL     # Mainnet-only sentinel

# Or via HTTP API (requires operator token when auth is enabled):
curl -X POST http://127.0.0.1:18420/v1/automation/kill \
  -H "Content-Type: application/json" \
  -d '{"enabled":true}'
```

### Encrypted WAL-Safe Backups (`NKTBAK02`)

```sh
nektar ops backup now --out ./backups --keep 14
nektar ops backup verify --dir ./backups
```

Covers `nektar.sqlite`, `wallet/wallet.sqlite`, `bstore/`, `NETWORK`, `spend-guard.json`, `client-txs/`, and `hub_host/` using streamed 1 MiB chunked AES-256-GCM + BRC-42 WAL-safe `VACUUM INTO` snapshots. For cold filesystem copies, stop the daemon (`nektar down`) first.

---

## 5. Experimental Overlay Hub Operations (`--enable-market`)

If you are hosting an optional bare-origin LightBSV Overlay Hub (`nektar hub up|status|logs|down`), see [experimental/DOCKING-AND-HUBS.md](experimental/DOCKING-AND-HUBS.md), [experimental/RUNBOOK-MULTI-HUB.md](experimental/RUNBOOK-MULTI-HUB.md), and [MAINNET-CANARY.md](MAINNET-CANARY.md).
