# OpenTofu / Terraform IaC — Hetzner EU Primary Spine & Overlay Hub (`nektar.run` + `overlay.nektar.run`)
#
# Usage:
#   cd deploy/iac/hetzner
#   tofu init && tofu plan -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)"
#   tofu apply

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
  description = "Detached persistent ext4 SSD volume size in GiB (SQLite WAL + BEEF + bstore)"
}

variable "admin_ssh_cidrs" {
  type        = list(string)
  description = "Allowed CIDR ranges for SSH administration + GitHub Actions deploy runner"
  default     = ["0.0.0.0/0", "::/0"]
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

# Hypervisor firewall: ONLY 80/443 public; :18420/:18430/:18432 and /admin/* are never exposed!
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

# Detached persistent volume so VM rebuilds/resizes never touch SQLite WAL, wallet, or BEEF blobs!
resource "hcloud_volume" "nektar_data" {
  name              = "nektar-mainnet-data"
  size              = var.data_volume_gb
  location          = var.location
  format            = "ext4"
  delete_protection = true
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
  user_data          = file("${path.module}/../cloud-init.overlay.yaml")

  public_net {
    ipv4         = hcloud_primary_ip.ipv4.id
    ipv4_enabled = true
    ipv6_enabled = true
  }
}

resource "hcloud_volume_attachment" "nektar_data_attach" {
  volume_id = hcloud_volume.nektar_data.id
  server_id = hcloud_server.spine.id
  automount = true
}

output "overlay1_ipv4" {
  value       = hcloud_primary_ip.ipv4.ip_address
  description = "Point A records for nektar.run and overlay.nektar.run here"
}

output "overlay1_data_device" {
  value = hcloud_volume.nektar_data.linux_device
}
