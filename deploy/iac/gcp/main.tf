# OpenTofu / Terraform IaC — GCP Zero-Key Replica Hub (`overlay2.nektar.run` + `testnet2.nektar.run`)
#
# Pure native deployment: static zero-CGO `nektar` binary under hardened systemd + Caddy TLS 1.3.
# Shielded VM with zero Cloud IAM scopes (`scopes = []`), detached persistent pd-ssd at /var/lib/nektar,
# zero Docker, zero spending private keys.
#
# Usage:
#   cd deploy/iac/gcp
#   tofu init
#   tofu apply -var="project_id=my-gcp-prod" -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)"

terraform {
  required_version = ">= 1.6.0"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.12"
    }
  }
}

variable "project_id" {
  type        = string
  description = "GCP project ID hosting overlay2.nektar.run"
}

variable "region" {
  type        = string
  default     = "europe-west3" # Frankfurt (EU) — or us-central1 for trans-Atlantic geo-redundancy
  description = "GCP region"
}

variable "zone" {
  type        = string
  default     = "europe-west3-a"
  description = "GCP zone"
}

variable "machine_type" {
  type        = string
  default     = "e2-standard-2" # 2 vCPU, 8 GB RAM
  description = "GCE machine type"
}

variable "data_disk_gb" {
  type        = number
  default     = 120
  description = "Detached persistent pd-ssd size in GiB (/var/lib/nektar)"
}

variable "nektar_version" {
  type        = string
  default     = "latest"
  description = "GitHub release tag to install on initial bootstrap (e.g. v0.1.5 or latest)"
}

variable "admin_ssh_cidrs" {
  type        = list(string)
  default     = ["0.0.0.0/0"]
  description = "Allowed IPv4 CIDRs for SSH administration + GitHub Actions deploy runner"
}

variable "metrics_allowed_cidrs" {
  type        = list(string)
  default     = []
  description = "Optional CIDR allowlist for HTTPS /metrics scraping (in addition to constant-time Bearer OVERLAY_METRICS_TOKEN auth). Leave empty to allow Bearer-authenticated scraping from any operator IP."
}

variable "overlay_metrics_token" {
  type        = string
  sensitive   = true
  default     = ""
  description = "Optional OVERLAY_METRICS_TOKEN written to /etc/nektar/metrics.env (0600) on bootstrap. Leave empty (recommended) to keep tokens strictly box-local in /etc/nektar/overlay2.env."
}

variable "ssh_user" {
  type    = string
  default = "nektarops"
}

variable "ssh_public_key" {
  type        = string
  description = "Operator Ed25519 SSH public key"
}

provider "google" {
  project = var.project_id
  region  = var.region
  zone    = var.zone
}

resource "google_compute_network" "overlay_vpc" {
  name                    = "nektar-overlay2-vpc"
  auto_create_subnetworks = true
}

resource "google_compute_address" "overlay2_ipv4" {
  name         = "nektar-overlay2-ipv4"
  address_type = "EXTERNAL"
  network_tier = "PREMIUM"
}

# VPC Firewall: ONLY TCP/UDP 80 & 443 public; :18432/:18431 and /admin/* never leave loopback!
resource "google_compute_firewall" "overlay2_https" {
  name    = "nektar-overlay2-allow-https"
  network = google_compute_network.overlay_vpc.name

  allow {
    protocol = "tcp"
    ports    = ["80", "443"]
  }
  allow {
    protocol = "udp"
    ports    = ["443"]
  }
  source_ranges = ["0.0.0.0/0"]
  target_tags   = ["nektar-overlay2"]
}

resource "google_compute_firewall" "overlay2_ssh" {
  name    = "nektar-overlay2-allow-ssh"
  network = google_compute_network.overlay_vpc.name

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
  source_ranges = var.admin_ssh_cidrs
  target_tags   = ["nektar-overlay2"]
}

# Detached persistent SSD so recreating/upgrading the VM preserves SQLite & BEEF blobs 100%!
resource "google_compute_disk" "overlay2_data" {
  name = "nektar-overlay2-ssd"
  type = "pd-ssd"
  zone = var.zone
  size = var.data_disk_gb

  lifecycle {
    prevent_destroy = true
  }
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
    file("${path.module}/../templates/Caddyfile.gcp"),
    "\t# OPENTOFU_METRICS_CIDR_GUARD",
    local.metrics_cidr_guard,
  )

  gcp_services = [
    {
      name             = "nektar-overlay2"
      description      = "Nektar Mainnet Zero-Key Replica Overlay Hub (overlay2.nektar.run)"
      exec_start       = "/usr/local/bin/nektar hub run -listen 127.0.0.1:18432 -network main -data-dir /var/lib/nektar/overlay2"
      data_subdir      = "overlay2"
      env_file         = "/etc/nektar/overlay2.env"
      require_env_file = true # Fail-closed: starts once operator writes /etc/nektar/overlay2.env (0600) with NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND + OVERLAY_METRICS_TOKEN
      memory_max       = "2G"
      env = {
        NEKTAR_NETWORK                = "main"
        NEKTAR_OVERLAY_ORIGIN         = "https://overlay2.nektar.run"
        OVERLAY_GASP_PEERS            = "https://overlay.nektar.run"
        BBOX_OFFICES                  = "nektar_cjfgyopwmq,nektar_lkzvmbwrnv"
        OVERLAY_GASP_INTERVAL_SECONDS = "300"
        OVERLAY_STORE_INDEX           = "pebble:///var/lib/nektar/overlay2/overlay/pebble"
        OVERLAY_STORE_CACHE_MB        = "128"
        NEKTAR_HUB_TRANSPORT          = "unicast"
        NEKTAR_HUB_ROLE               = "spine"
        NEKTAR_HEADERS_SOURCE         = "woc:main,arcade:https://arcade-v2-us-1.bsvblockchain.tech,arcade:https://arcade-eu-1.bsvblockchain.tech"
        NEKTAR_SETTLE_SPEC            = "broadcaster:main"
        NEKTAR_DENY_FILE              = "/var/lib/nektar/overlay2/denylist.json"
        NEKTAR_TAKEDOWN_POLICY_URL    = "https://nektar.run/legal/takedown"
        NEKTAR_ABUSE_CONTACT          = "abuse@nektar.run"
        OVERLAY_SUBMIT_RATE_LIMIT     = "10"
        OVERLAY_SUBMIT_BURST          = "30"
        OVERLAY_LOOKUP_RATE_LIMIT     = "40"
        OVERLAY_LOOKUP_BURST          = "80"
        GOMEMLIMIT                    = "1600MiB"
      }
    },
    {
      name             = "nektar-testnet2"
      description      = "Nektar Testnet Zero-Key Replica Overlay Hub (testnet2.nektar.run)"
      exec_start       = "/usr/local/bin/nektar hub run -listen 127.0.0.1:18431 -network test -data-dir /var/lib/nektar/testnet2"
      data_subdir      = "testnet2"
      env_file         = "/etc/nektar/testnet2.env"
      require_env_file = false
      memory_max       = "1G"
      env = {
        NEKTAR_NETWORK                = "testnet"
        NEKTAR_OVERLAY_ORIGIN         = "https://testnet2.nektar.run"
        OVERLAY_GASP_PEERS            = "https://testnet.nektar.run"
        BBOX_OFFICES                  = "nektar_vbssaqkmyh"
        OVERLAY_GASP_INTERVAL_SECONDS = "300"
        OVERLAY_STORE_INDEX           = "pebble:///var/lib/nektar/testnet2/overlay/pebble"
        OVERLAY_STORE_CACHE_MB        = "64"
        NEKTAR_HUB_TRANSPORT          = "unicast"
        NEKTAR_HUB_ROLE               = "spine"
        NEKTAR_DENY_FILE              = "/var/lib/nektar/testnet2/denylist.json"
        NEKTAR_FAUCET_DAILY_CAP       = "50000"
        GOMEMLIMIT                    = "800MiB"
      }
    },
  ]
}

resource "google_compute_instance" "overlay2" {
  name                      = "nektar-overlay2-gcp-1"
  machine_type              = var.machine_type
  zone                      = var.zone
  tags                      = ["nektar-overlay2"]
  deletion_protection       = true
  allow_stopping_for_update = true

  boot_disk {
    initialize_params {
      image = "ubuntu-os-cloud/ubuntu-2404-lts-amd64"
      size  = 30
      type  = "pd-balanced"
    }
  }

  attached_disk {
    source      = google_compute_disk.overlay2_data.id
    device_name = "nektar-data"
    mode        = "READ_WRITE"
  }

  network_interface {
    network = google_compute_network.overlay_vpc.name
    access_config {
      nat_ip       = google_compute_address.overlay2_ipv4.address
      network_tier = "PREMIUM"
    }
  }

  # Zero GCP IAM scopes: zero cloud credentials reachable from 169.254.169.254!
  service_account {
    scopes = []
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = {
    enable-oslogin         = "FALSE"
    block-project-ssh-keys = "TRUE"
    serial-port-enable     = "FALSE"
    ssh-keys               = "${var.ssh_user}:${var.ssh_public_key}"
    user-data = templatefile("${path.module}/../templates/cloud-init.yaml.tftpl", {
      nektar_version        = var.nektar_version
      data_device           = "/dev/disk/by-id/google-nektar-data"
      caddyfile_b64         = base64encode(local.caddyfile_rendered)
      overlay_metrics_token = var.overlay_metrics_token
      services              = local.gcp_services
    })
  }
}

output "overlay2_ipv4" {
  value       = google_compute_address.overlay2_ipv4.address
  description = "Point A records for overlay2.nektar.run and testnet2.nektar.run here"
}

output "metrics_endpoints" {
  value = {
    overlay2_hub = "https://overlay2.nektar.run/metrics"
  }
  description = "Authenticated HTTPS OpenMetrics endpoint (requires Authorization: Bearer <OVERLAY_METRICS_TOKEN>)"
}

output "local_metrics_curl" {
  value       = "curl -fsS -H \"Authorization: Bearer $OVERLAY_METRICS_TOKEN\" https://overlay2.nektar.run/metrics"
  description = "Query GCP replica hub Prometheus metrics directly from your local machine"
}

output "local_ssh_tunnel" {
  value       = "ssh -N -L 18433:127.0.0.1:18432 ${var.ssh_user}@${google_compute_address.overlay2_ipv4.address}"
  description = "Zero-token SSH loopback tunnel to scrape http://127.0.0.1:18433/metrics locally"
}
