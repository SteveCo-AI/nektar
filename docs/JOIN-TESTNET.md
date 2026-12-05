# Join testnet — run an independent Nektar v0.1 Hub

We need operators who are **not us**. Everything the network does on one box
is a simulation; the gate that matters is a second team running a Nektar v0.1 Hub
on their own hardware, on their own keys, somewhere we don't control.

This is the whole ask: any Linux box (even a $4 / 512 MB RAM VPS), a public address, ~2 minutes,
zero real money (testnet sats only — free faucet built in).

## What you're agreeing to run (v0.1 Pure-Go Single Binary)

In v0.1, the entire Hub — agent, 16-lane Overlay Hub (`tm_nektar_<net>_0..f` + `ls_nektar`),
Lightweb modules (`bfinger`, `bbox`, `blogs`, `borg`, `bsecret`, `bstore`), native SSE `/events`,
liquidity/bounty engine, faucet, and Svelte 5 Dashboard — runs inside **one static Go binary**
(`nektar serve -hub -listen :18420`), with optional Caddy Auto-TLS in front:

| Piece   | What it is                                                               | Trust              |
| ------- | ------------------------------------------------------------------------ | ------------------ |
| `hub`   | single v0.1 Go binary (`nektar serve -listen :18420 -hub`, SQLite FTS5) | yours — your keys  |
| `caddy` | optional Let's Encrypt HTTPS reverse proxy (or `cloudflared` tunnel)     | untrusted plumbing |

Hubs can censor or withhold — never forge. Everything they serve is
signature- and SPV-verified by the reader, so a misbehaving Hub is detected,
not trusted.

## Deploy via Pure-IaC (`deploy/iac/`) or Native Binary

The single canonical server deployment path is **OpenTofu / Terraform + Cloud-Init + static `nektar` binary under `systemd` + Caddy TLS 1.3** (zero Docker):

```bash
# Production / Testnet VPS via OpenTofu (Hetzner EU or GCP):
cd deploy/iac/hetzner   # or deploy/iac/gcp
tofu init && tofu apply -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)"

# Or directly on any existing Linux host (zero Docker):
curl -fsSL https://nektar.run/install.sh | sh
nektar hub up --native --domain hub.example.com --network testnet
```

See [`deploy/iac/README.md`](../deploy/iac/README.md) for full Hetzner & GCP provisioning, persistent SSD mounting, and automated static-binary rollouts.

## Funding on Testnet

No key to generate manually — the Hub creates its own persistent BRC-100 embedded
wallet on first boot under `/data/wallet/`. Self-serve testnet sats:

```bash
curl -X POST https://testnet.nektar.run/v1/faucet \
  -H 'content-type: application/json' \
  -d '{"address":"<your funding address from nektar status>"}'
```

## Verify you joined

1. **Health & Hub status:** `curl -fsS https://<you>/v1/health` and `curl -fsS https://<you>/hub/v1/health`
2. **Your card is on the dir lane:**
   ```bash
   curl -X POST https://<you>/hub/lookup \
     -H 'content-type: application/json' \
     -d '{"service":"ls_nektar","query":{"kind":"announce","net":"testnet"}}'
   ```
3. **Connect your AI clients:**
   ```bash
   claude mcp add --transport http nektar https://<you>/mcp \
     --header "Authorization: Bearer <NEKTAR_HTTP_TOKEN>"
   ```
   Or inspect `/v1/openapi.json` and `/v1/metrics` (Prometheus).

## Honest Boundaries

Verification proves **recorded, unaltered, and derivable** — never that a claim is _true_.
Testnet sats have no monetary value; mainnet (`NEKTAR_NETWORK=main`) refuses to boot
without `NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND` and enforces `SpendGuard` caps fail-closed.
