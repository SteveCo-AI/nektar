# OpenTofu / Terraform IaC — Hetzner EU Primary Hub (`nektar.run` + `overlay.nektar.run` + `testnet.nektar.run`)
#
# Pure native deployment: static zero-CGO `nektar` binary under hardened systemd + Caddy TLS 1.3.
# Zero Docker, zero Compose files, detached persistent SSD at /var/lib/nektar.
#
# Usage:
#   cd deploy/iac/hetzner
#   tofu init
#   tofu apply -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)"

terraform {
  required_version = ">= 1.6.0"
  required_providers {
    hcloud = {
      source  = "hetznercloud/hcloud"
      version = "~> 1.49"
    }
  }
}

variable "hcloud_token" {
  type        = string
  sensitive   = true
  description = "Hetzner Cloud API token (or set HCLOUD_TOKEN env var)"
  default     = null
}

variable "location" {
  type        = string
  default     = "fsn1" # Falkenstein (DE/EU)
  description = "Hetzner EU datacenter location (fsn1, nbg1, hel1)"
}

variable "server_type" {
  type        = string
  default     = "cpx31" # 4 vCPU AMD, 8 GB RAM
  description = "Hetzner Cloud instance size"
}

variable "data_volume_gb" {
  type        = number
  default     = 120
  description = "Detached persistent ext4 SSD volume size in GiB (/var/lib/nektar)"
}

variable "nektar_version" {
  type        = string
  default     = "latest"
  description = "GitHub release tag to install on initial bootstrap (e.g. v0.1.5 or latest)"
}

variable "admin_ssh_cidrs" {
  type        = list(string)
  description = "Allowed CIDR ranges for SSH administration + GitHub Actions deploy runner"
  default     = ["0.0.0.0/0", "::/0"]
}

variable "metrics_allowed_cidrs" {
  type        = list(string)
  description = "Optional CIDR allowlist for HTTPS /metrics scraping (in addition to constant-time Bearer OVERLAY_METRICS_TOKEN auth). Leave empty to allow Bearer-authenticated scraping from any operator IP."
  default     = []
}

variable "overlay_metrics_token" {
  type        = string
  sensitive   = true
  description = "Optional OVERLAY_METRICS_TOKEN written to /etc/nektar/metrics.env (0600) on bootstrap. Leave empty (recommended) to keep tokens strictly box-local in /etc/nektar/mainnet.env."
  default     = ""
}

variable "ssh_public_key" {
  type        = string
  description = "Operator Ed25519 SSH public key"
}

provider "hcloud" {
  token = var.hcloud_token
}

resource "hcloud_ssh_key" "operator" {
  name       = "nektar-mainnet-operator"
  public_key = var.ssh_public_key
}

resource "hcloud_primary_ip" "ipv4" {
  name          = "nektar-mainnet-ipv4"
  datacenter    = "${var.location}-dc14"
  type          = "ipv4"
  assignee_type = "server"
  auto_delete   = false
}

# Hypervisor firewall: ONLY 80/443 public; :18420/:18430/:18432 and /admin/* never leave loopback!
resource "hcloud_firewall" "overlay_edge" {
  name = "nektar-mainnet-edge-fw"

  rule {
    direction  = "in"
    protocol   = "tcp"
    port       = "80"
    source_ips = ["0.0.0.0/0", "::/0"]
  }
  rule {
    direction  = "in"
    protocol   = "tcp"
    port       = "443"
    source_ips = ["0.0.0.0/0", "::/0"]
  }
  rule {
    direction  = "in"
    protocol   = "udp"
    port       = "443"
    source_ips = ["0.0.0.0/0", "::/0"]
  }
  rule {
    direction  = "in"
    protocol   = "tcp"
    port       = "22"
    source_ips = var.admin_ssh_cidrs
  }
}

# Detached persistent SSD so VM rebuilds/resizes never touch SQLite WAL, wallet, backups, or BEEF blobs!
resource "hcloud_volume" "nektar_data" {
  name              = "nektar-mainnet-data"
  size              = var.data_volume_gb
  location          = var.location
  format            = "ext4"
  delete_protection = true
}

locals {
  metrics_cidr_guard = length(var.metrics_allowed_cidrs) > 0 ? join("\n", [
    "\t@metrics_denied_ip {",
    "\t\tpath /metrics /metrics/*",
    "\t\tnot remote_ip ${join(" ", var.metrics_allowed_cidrs)}",
    "\t}",
    "\thandle @metrics_denied_ip {",
    "\t\trespond 403",
    "\t}",
  ]) : ""

  caddyfile_rendered = replace(
    file("${path.module}/../templates/Caddyfile.hetzner"),
    "\t# OPENTOFU_METRICS_CIDR_GUARD",
    local.metrics_cidr_guard,
  )

  hetzner_services = [
    {
      name             = "nektar-mainnet"
      description      = "Nektar Mainnet Spine & Bare-Origin Overlay Hub (nektar.run + overlay.nektar.run)"
      exec_start       = "/usr/local/bin/nektar serve -listen 127.0.0.1:18430 -hub -hub-listen 127.0.0.1:18432"
      data_subdir      = "mainnet"
      env_file         = "/etc/nektar/mainnet.env"
      require_env_file = true # Fail-closed: starts once operator writes /etc/nektar/mainnet.env (0600) with NEKTAR_HTTP_TOKEN + NEKTAR_OPERATOR_TOKEN
      memory_max       = "2G"
      env = {
        NEKTAR_NETWORK                    = "main"
        NEKTAR_DATA_DIR                   = "/var/lib/nektar/mainnet"
        NEKTAR_BACKUP_DIR                 = "/var/lib/nektar/backups/mainnet"
        NEKTAR_BACKUP_INTERVAL            = "6h"
        NEKTAR_BACKUP_KEEP                = "14"
        NEKTAR_EMBED_HUB                  = "1"
        NEKTAR_PUBLIC_URL                 = "https://nektar.run"
        NEKTAR_OVERLAY_ORIGIN             = "https://overlay.nektar.run"
        NEKTAR_MARKET_HOSTS               = "https://overlay.nektar.run,https://overlay2.nektar.run"
        NEKTAR_BSTORE_PROVIDERS           = "https://overlay.nektar.run"
        OVERLAY_GASP_PEERS                = "https://overlay2.nektar.run"
        BBOX_OFFICES                      = "nektar_cjfgyopwmq"
        OVERLAY_GASP_INTERVAL_SECONDS     = "300"
        OVERLAY_STORE_INDEX               = "pebble:///var/lib/nektar/mainnet/hub_host/overlay/pebble"
        OVERLAY_STORE_CACHE_MB            = "128"
        NEKTAR_HUB_TRANSPORT              = "unicast"
        NEKTAR_HUB_ROLE                   = "spine"
        NEKTAR_HUB_FEE_PRESET             = "hybrid"
        NEKTAR_TRUST_PROXY                = "1"
        NEKTAR_HEADERS_SOURCE             = "woc:main,arcade:https://arcade-v2-us-1.bsvblockchain.tech,arcade:https://arcade-eu-1.bsvblockchain.tech"
        NEKTAR_SETTLE_SPEC                = "broadcaster:main"
        NEKTAR_SETTLE_DEPTH               = "6"
        NEKTAR_DENY_FILE                  = "/var/lib/nektar/mainnet/denylist.json"
        NEKTAR_TAKEDOWN_POLICY_URL        = "https://nektar.run/legal/takedown"
        NEKTAR_ABUSE_CONTACT              = "abuse@nektar.run"
        NEKTAR_SPONSOR_ENABLED            = "0"
        NEKTAR_SPONSOR_RESERVE_FLOOR_SATS = "250000"
        NEKTAR_MAX_FEE_PER_TX             = "2000"
        NEKTAR_MAX_SPEND_PER_DAY          = "25000"
        NEKTAR_FAUCET_DAILY_CAP           = "0"
        NEKTAR_MAX_MTP_DRIFT_MIN          = "120"
        GOMEMLIMIT                        = "1600MiB"
      }
    },
    {
      name             = "nektar-testnet"
      description      = "Nektar Testnet Spine, Starter-Fuel Faucet & Bare-Origin Overlay Hub (testnet.nektar.run)"
      exec_start       = "/usr/local/bin/nektar serve -listen 127.0.0.1:18421 -hub -hub-listen 127.0.0.1:18420 -network testnet -data-dir /var/lib/nektar/testnet"
      data_subdir      = "testnet"
      env_file         = "/etc/nektar/testnet.env"
      require_env_file = false
      memory_max       = "1G"
      env = {
        NEKTAR_NETWORK                    = "testnet"
        NEKTAR_DATA_DIR                   = "/var/lib/nektar/testnet"
        NEKTAR_EMBED_HUB                  = "1"
        NEKTAR_PUBLIC_URL                 = "https://testnet.nektar.run"
        NEKTAR_OVERLAY_ORIGIN             = "https://testnet.nektar.run"
        OVERLAY_GASP_PEERS                = "https://testnet2.nektar.run"
        BBOX_OFFICES                      = "nektar_vbssaqkmyh"
        OVERLAY_GASP_INTERVAL_SECONDS     = "300"
        OVERLAY_STORE_INDEX               = "pebble:///var/lib/nektar/testnet/hub_host/overlay/pebble"
        OVERLAY_STORE_CACHE_MB            = "64"
        NEKTAR_HUB_TRANSPORT              = "unicast"
        NEKTAR_HUB_ROLE                   = "spine"
        NEKTAR_TRUST_PROXY                = "1"
        NEKTAR_HEADERS_SOURCE             = "arcade:https://arcade-testnet-eu-1.bsvblockchain.tech,arcade:https://arcade-testnet-us-1.bsvblockchain.tech,woc:test"
        NEKTAR_DENY_FILE                  = "/var/lib/nektar/testnet/denylist.json"
        NEKTAR_SPONSOR_ENABLED            = "1"
        NEKTAR_SPONSOR_RESERVE_FLOOR_SATS = "5000"
        NEKTAR_FAUCET_DAILY_CAP           = "50000"
        GOMEMLIMIT                        = "800MiB"
      }
    },
  ]
}

resource "hcloud_server" "spine" {
  name               = "nektar-mainnet-hetzner-1"
  image              = "ubuntu-24.04"
  server_type        = var.server_type
  location           = var.location
  ssh_keys           = [hcloud_ssh_key.operator.id]
  firewall_ids       = [hcloud_firewall.overlay_edge.id]
  backups            = true
  delete_protection  = true
  rebuild_protection = true

  user_data = templatefile("${path.module}/../templates/cloud-init.yaml.tftpl", {
    nektar_version        = var.nektar_version
    data_device           = hcloud_volume.nektar_data.linux_device
    caddyfile_b64         = base64encode(local.caddyfile_rendered)
    overlay_metrics_token = var.overlay_metrics_token
    services              = local.hetzner_services
  })

  public_net {
    ipv4         = hcloud_primary_ip.ipv4.id
    ipv4_enabled = true
    ipv6_enabled = true
  }
}

resource "hcloud_volume_attachment" "nektar_data_attach" {
  volume_id = hcloud_volume.nektar_data.id
  server_id = hcloud_server.spine.id
  automount = false
}

output "overlay1_ipv4" {
  value       = hcloud_primary_ip.ipv4.ip_address
  description = "Point A records for nektar.run, overlay.nektar.run, and testnet.nektar.run here"
}

output "overlay1_data_device" {
  value = hcloud_volume.nektar_data.linux_device
}

output "metrics_endpoints" {
  value = {
    overlay_hub = "https://overlay.nektar.run/metrics"
    agent_spine = "https://nektar.run/metrics"
    testnet_hub = "https://testnet.nektar.run/metrics"
  }
  description = "Authenticated HTTPS OpenMetrics endpoints (require Authorization: Bearer <OVERLAY_METRICS_TOKEN|NEKTAR_HTTP_TOKEN>)"
}

output "local_metrics_curl" {
  value       = "curl -fsS -H \"Authorization: Bearer $OVERLAY_METRICS_TOKEN\" https://overlay.nektar.run/metrics"
  description = "Query Hetzner primary hub Prometheus metrics directly from your local machine"
}

output "local_ssh_tunnel" {
  value       = "ssh -N -L 18432:127.0.0.1:18432 -L 18430:127.0.0.1:18430 root@${hcloud_primary_ip.ipv4.ip_address}"
  description = "Zero-token SSH loopback tunnel to scrape http://127.0.0.1:18432/metrics and http://127.0.0.1:18430/metrics locally"
}
