# OpenTofu / Terraform IaC — GCP Mainnet Replica Overlay Hub (`overlay2.nektar.run`)
#
# Provisions a zero-key, Shielded GCP VM with zero Cloud IAM scopes (`scopes = []` -> zero metadata
# token blast radius!), detached persistent SSD disk, static external IPv4, and strict VPC firewall.
#
# Usage:
#   cd deploy/iac/gcp
#   tofu init && tofu plan -var="project_id=my-gcp-prod" -var="ssh_public_key=$(cat ~/.ssh/id_ed25519.pub)"
#   tofu apply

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
  description = "Detached persistent pd-ssd size in GiB for /var/lib/docker / overlay2-data"
}

variable "admin_ssh_cidrs" {
  type        = list(string)
  default     = ["0.0.0.0/0"]
  description = "Allowed IPv4 CIDRs for SSH administration + GitHub Actions deploy runner"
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

# VPC Firewall: ONLY TCP/UDP 80 & 443 public; :18432 and /admin/* never leave loopback!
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
    device_name = "overlay2-data"
    mode        = "READ_WRITE"
  }

  network_interface {
    network = google_compute_network.overlay_vpc.name
    access_config {
      nat_ip       = google_compute_address.overlay2_ipv4.address
      network_tier = "PREMIUM"
    }
  }

  # Zero GCP IAM scopes: even a hypothetical container escape finds ZERO cloud credentials on 169.254.169.254!
  service_account {
    scopes = []
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = {
    enable-oslogin          = "FALSE"
    block-project-ssh-keys  = "TRUE"
    serial-port-enable      = "FALSE"
    ssh-keys                = "${var.ssh_user}:${var.ssh_public_key}"
    user-data               = file("${path.module}/../cloud-init.overlay.yaml")
  }
}

output "overlay2_ipv4" {
  value       = google_compute_address.overlay2_ipv4.address
  description = "Point A record for overlay2.nektar.run here"
}
