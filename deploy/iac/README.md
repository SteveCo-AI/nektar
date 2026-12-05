# Nektar Pure-IaC Hub Deployment (`deploy/iac/`)

Nektar has **one single, canonical server deployment path**: declarative **OpenTofu / Terraform** + **Cloud-Init** + the static zero-CGO `nektar` binary running natively under hardened `systemd` behind Caddy TLS 1.3.

**Zero Docker. Zero Compose files. Zero sidecars.**

## Layout

```text
deploy/iac/
├── hetzner/main.tf                 # Primary EU Spine (nektar.run + overlay.nektar.run + testnet.nektar.run)
├── gcp/main.tf                     # Zero-Key Replica (overlay2.nektar.run + testnet2.nektar.run)
└── templates/
    ├── cloud-init.yaml.tftpl       # Shared zero-Docker VM bootstrap (sysctl, ufw, SSD mount, Caddy, systemd)
    ├── Caddyfile.hetzner           # Single source of truth for Hetzner TLS & /admin/* -> 403
    └── Caddyfile.gcp               # Single source of truth for GCP TLS & /admin/* -> 403
```

## 1. Provision Hetzner Primary (EU)

```bash
cd deploy/iac/hetzner
export HCLOUD_TOKEN="<hetzner-api-token>"
tofu init
tofu apply -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)"
```

Point DNS `A` records for `nektar.run`, `overlay.nektar.run`, and `testnet.nektar.run` to `overlay1_ipv4`.
Then create the box-local `0600` secrets file to arm Mainnet:

```bash
ssh root@<overlay1_ipv4> 'install -m 0600 /dev/null /etc/nektar/mainnet.env'
# Populate /etc/nektar/mainnet.env with:
#   NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND
#   NEKTAR_HTTP_TOKEN=<32-byte-hex>
#   NEKTAR_OPERATOR_TOKEN=<32-byte-hex>
#   OVERLAY_METRICS_TOKEN=<32-byte-hex>
ssh root@<overlay1_ipv4> 'systemctl start nektar-mainnet && nektar doctor --mainnet --hub --data-dir /var/lib/nektar/mainnet'
```

## 2. Provision GCP Zero-Key Replica (US / EU)

```bash
cd deploy/iac/gcp
tofu init
tofu apply \
  -var="project_id=<your-gcp-project>" \
  -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)"
```

Point DNS `A` records for `overlay2.nektar.run` and `testnet2.nektar.run` to `overlay2_ipv4`.
Create `/etc/nektar/overlay2.env` (`0600`, owned by `root:root`) with `NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND` and `OVERLAY_METRICS_TOKEN=<32-byte-hex>`, then start the replica:

```bash
ssh nektarops@<overlay2_ipv4> 'sudo systemctl start nektar-overlay2'
```

## 3. Continuous Rollouts & Instant Rollback

Every successful `release` workflow automatically runs [deploy.yml](../../.github/workflows/deploy.yml):
1. Downloads the CI-built reproducible `nektar-linux-amd64.tar.gz` binary and verifies its SHA-256 on the host.
2. Saves `/usr/local/bin/nektar` -> `/usr/local/bin/nektar.prev` and atomically swaps in the new binary.
3. Validates and reloads `/etc/caddy/Caddyfile` from `deploy/iac/templates/Caddyfile.{hetzner,gcp}` (with automatic `.bak` restore on syntax error).
4. Restarts `systemd` units and checks `/readyz` + `/manifest.json` — rolling back automatically to `/usr/local/bin/nektar.prev` if any check fails.

## 4. Local Metrics & Observability Access (`/metrics`)

`/admin/*` is unconditionally blocked (`403`) at Caddy. `/metrics` is protected by **two layers**:

1. **Caddy edge guard (`metrics_guard`):** Rejects any request without `Authorization: Bearer <token>` with `403` at the edge (and optionally enforces `var.metrics_allowed_cidrs` via `not remote_ip ...`).
2. **Nektar constant-time Bearer auth:** Because Caddy sets `X-Forwarded-For`, `core.IsStrictDirectLoopback` returns `false` on proxied traffic and Nektar verifies `OVERLAY_METRICS_TOKEN` (hubs) or `NEKTAR_HTTP_TOKEN` / `NEKTAR_OPERATOR_TOKEN` (`nektar.run`) in constant time (fail-closed `403` when unset).

### Option A — Direct HTTPS from your local machine (Bearer token)

```bash
# Hetzner EU Primary Hub (`overlay.nektar.run`)
curl -fsS -H "Authorization: Bearer $OVERLAY_METRICS_TOKEN" https://overlay.nektar.run/metrics

# GCP Replica Hub (`overlay2.nektar.run`)
curl -fsS -H "Authorization: Bearer $OVERLAY2_METRICS_TOKEN" https://overlay2.nektar.run/metrics

# Hetzner Agent Spine (`nektar.run`)
curl -fsS -H "Authorization: Bearer $NEKTAR_HTTP_TOKEN" https://nektar.run/metrics
```

To additionally restrict HTTPS `/metrics` to your workstation/VPN IP(s) in OpenTofu:

```bash
tofu apply \
  -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)" \
  -var='metrics_allowed_cidrs=["<your-ip>/32"]'
```

*(For GitHub Actions `deploy.yml` rollouts, you can also set the repository variable `METRICS_ALLOWED_CIDRS` to a space-separated CIDR list so Caddy reloads preserve the same IP allowlist.)*

### Option B — Zero-token SSH loopback tunnel

```bash
# Hetzner primary (:18432 hub + :18430 spine)
ssh -N -L 18432:127.0.0.1:18432 -L 18430:127.0.0.1:18430 root@<overlay1_ipv4>
curl -fsS http://127.0.0.1:18432/metrics

# GCP replica (:18433 -> remote :18432)
ssh -N -L 18433:127.0.0.1:18432 nektarops@<overlay2_ipv4>
curl -fsS http://127.0.0.1:18433/metrics
```

Run `tofu output` in `deploy/iac/hetzner` or `deploy/iac/gcp` to print the exact endpoints, `curl` commands, and SSH tunnel lines for each host.

## Why Zero-Docker + Pure IaC?

- **Detached SSD persistence:** Both `hcloud_volume` (`delete_protection = true`) and `google_compute_disk` (`prevent_destroy = true`) mount at `/var/lib/nektar`, so rebuilding or resizing a VM never touches SQLite WAL, keys, backups, or `bstore` blobs.
- **No firewall bypasses:** No Docker daemon mutating `iptables` behind `ufw` — only ports `80/443` (and restricted `22`) are open at both the cloud hypervisor firewall and host `ufw`.
- **Kernel-level isolation:** Every unit runs as unprivileged `nektar:nektar` with `ProtectSystem=strict`, `ProtectHome=true`, `PrivateTmp=true`, `NoNewPrivileges=true`, and `MemoryMax`.
- **Zero-scope GCP VM:** `service_account { scopes = [] }` guarantees zero cloud credentials on `169.254.169.254`.
