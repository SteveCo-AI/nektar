# Multi-Hub Mainnet Operator Runbook (`overlay.nektar.run` + `overlay2.nektar.run`)

## Topology Overview (Zero-Docker Pure-IaC under `deploy/iac/`)

- **Hub 1 — Hetzner (DE/EU, `overlay.nektar.run` / `nektar.run`):**
  - Provisioned via `deploy/iac/hetzner/main.tf` (detached ext4 SSD mounted at `/var/lib/nektar`, hardened `systemd` unit `nektar-mainnet.service`).
  - Agent & Market API: `127.0.0.1:18430` + Bare-Origin LightBSV Overlay Host: `127.0.0.1:18432`
  - Caddy Edge: `deploy/iac/templates/Caddyfile.hetzner` (`flush_interval -1`, `/admin/* -> 403`, `log { output discard }`)
- **Hub 2 — GCP (`overlay2.nektar.run`):**
  - Provisioned via `deploy/iac/gcp/main.tf` (Shielded VM, `scopes = []`, detached `pd-ssd` at `/var/lib/nektar`, hardened `systemd` unit `nektar-overlay2.service`).
  - Bare-Origin LightBSV Overlay Host (zero private keys): `127.0.0.1:18432`
  - Caddy Edge: `deploy/iac/templates/Caddyfile.gcp`
  - Symmetric BRC-88 GASP + `bcommon/module.Replayer` peer sync (`OVERLAY_GASP_PEERS` bidirectional, 30s interval)

---

## 1. Pre-Flight Verification (`nektar doctor --mainnet --hub`)

Run before promoting a release or after maintenance on either host:

```bash
nektar doctor --mainnet --hub --strict
curl -sf http://127.0.0.1:18432/readyz | jq .
```

- Exit code `0` = all checks (`PASS` / `green`).
- Exit code `1` = critical `FAIL` (`red`) or strict `WARN` (`amber`) — inspect `checks[]` and `nextSteps[]`.

---

## 2. Alert Response Playbooks

### `NektarGASPSyncLagHigh` / `NektarGASPSyncErrorsRising`
1. Inspect `/readyz` on both replicas:
   ```bash
   curl -sf https://overlay.nektar.run/readyz | jq .
   curl -sf https://overlay2.nektar.run/readyz | jq .
   ```
2. Verify `OVERLAY_GASP_PEERS` reachability and check container logs for transient TLS/DNS errors.
3. Replicas automatically resume from persisted `/data/state/gasp-cursors.json` and `last_interaction` SQLite cursors without full rescan.

### `NektarSPVHeaderStale` (`nektar_spv_tip_age_seconds > 7200`)
1. `/readyz` automatically returns `HTTP 503` (`reason: "spv_headers_stale"`) and `Watchdog` pauses autonomous node spending once header age exceeds `2h`.
2. Check upstream witnesses in `NEKTAR_HEADERS_SOURCE` (`woc:main`, BSVA Arcade US/EU).
3. Verify OS clock synchronization (`chronyc tracking` or `timedatectl status`).

### `NektarARCBreakersOpen` (`nektar_arc_endpoints_healthy == 0`)
1. Inspect `nektar doctor --mainnet --json | jq '.checks[] | select(.name=="arc_broadcaster")'`.
2. Default `broadcaster:main` fans out across 4 independent endpoints (BSVA US, BSVA EU, GorillaPool ARC, TAAL ARC) with automatic EWMA RTT sorting and `SEEN_IN_ORPHAN_MEMPOOL` ancestor rebroadcast.
3. If all 4 endpoints are unreachable, verify egress firewall rules on TCP/443.

### `NektarDiskSpaceLow`
1. Below `max(5 GiB, 8%)` free capacity, `bstore-provider` and `/chirp/v1/uploads` refuse new writes (`HTTP 507` / `ErrInsufficientDiskSpace`); below `512 MiB`, `/readyz` flips to `HTTP 503`.
2. Trigger immediate unreferenced overlay blob & idle topic GC over loopback:
   ```bash
   curl -sf -X POST "http://127.0.0.1:18432/admin/gc?rowless=1" | jq .
   ```
3. Prune old backup archives (`nektar backup status`) or expand the persistent volume.

### `NektarSponsorReserveLow`
1. Mainnet default is `NEKTAR_SPONSOR_ENABLED=0`. If enabled for campaigns, `POST /v1/postage/sponsor` halts automatically before wallet balance drops below `NEKTAR_SPONSOR_RESERVE_FLOOR_SATS` (`250,000` sats default).
2. Top up the funding address or set `NEKTAR_SPONSOR_ENABLED=0`.

---

## 3. EU / DSA / DMCA Takedown & Local Tombstoning (`HTTP 451`)

To block an illegal `sha256` CHIRP blob, `txid`, `pubkey`, `handle`, or `site` on Hetzner and GCP without altering global BSV consensus:

```bash
# 1. Add rule to hot-reloaded denylist.json + purge local overlay SQLite outputs & .beef file:
nektar moderate block \
  --kind txid \
  --value <64-hex-txid> \
  --reason "DSA notice #2026-001" \
  --hub-admin http://127.0.0.1:18432 \
  --deny-file /var/lib/nektar/mainnet/denylist.json

# 2. Repeat on overlay2.nektar.run (GCP) so neither replica serves or re-imports the item via GASP:
nektar moderate block \
  --kind txid \
  --value <64-hex-txid> \
  --reason "DSA notice #2026-001" \
  --hub-admin http://127.0.0.1:18432 \
  --deny-file /var/lib/nektar/overlay2/denylist.json
```

- Subsequent fetches/lookups return **`HTTP 451 Unavailable For Legal Reasons`** with RFC 7725 `Link: <https://nektar.run/legal/takedown>; rel="blocked-by"`.
- Tombstoned `txid`s keep a blobless `applied_txs` marker and `DenyList` guard so BRC-88 GASP peer sync **never resurrects** purged payloads.

---

## 4. Emergency Cash-Out & Compromised Key Recovery

- **100% Wallet + Postage-Tree Cash-Out (always preview with `--dry-run` first):**
  ```bash
  nektar wallet sweep --to <bsv-address-or-handle@domain> --include-carriers --dry-run
  nektar wallet sweep --to <bsv-address-or-handle@domain> --include-carriers --confirm I_UNDERSTAND
  ```
- **Emergency Handle Rotation / Revocation (using offline `0600` `handle-recovery.json`):**
  ```bash
  nektar handle rotate --kit ./handle-recovery.json --confirm I_UNDERSTAND
  # Or permanently retire handle + spend remaining bf\x02 carrier slots:
  nektar handle kill --kit ./handle-recovery.json --confirm I_UNDERSTAND
  ```
