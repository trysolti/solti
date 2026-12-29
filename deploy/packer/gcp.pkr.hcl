# solti worker image — GCP (solti-oss spec §7.4, decision B-3)
#
# `solti bake-image --cloud gcp` runs this template with packer using
# HOST-IAM credentials (ambient ADC — gcloud user or attached service
# account; no stored cloud keys, no secret files). The build VM connects
# via IAP so the bake opens NO public SSH port 22 anywhere (§7.2).
#
# Parameterized: project/region/image_family are REQUIRED vars supplied
# from the §3.1 config by the CLI — never hard-coded here.

packer {
  required_version = ">= 1.9.0"
}

variable "project" {
  type        = string
  description = "Host GCP project (from deployment.project_id; baked VMs live in the USER'S OWN account)"
}

variable "region" {
  type        = string
  description = "Bake region (from deployment.region)"
}

variable "image_family" {
  type        = string
  description = "Produced image family (default solti-worker-1, §7.4)"
}

variable "zone" {
  type    = string
  default = "us-central1-a"
}

variable "machine_type" {
  type    = string
  default = "e2-small"
}

variable "source_image_project" {
  type    = string
  default = "ubuntu-os-cloud"
}

variable "source_image_family" {
  type    = string
  default = "ubuntu-2404-lts-amd64" # §7.4 stock Ubuntu 24.04 LTS base
}

# Optional URL of a soltivm-init release artifact to preinstall in the
# image (faster first boot). Empty = the stock cloud-init fallback
# (deploy/cloud-init/stock-ubuntu-2404.yaml) performs the §7.2 pull on
# first boot instead — the accepted slower-cold-start trade-off (§7.4).
variable "soltivm_init_url" {
  type    = string
  default = ""
}

# Optional URL of the W11 agent harness release artifact (§7.5) to
# preinstall at /usr/local/bin/solti-harness. The §7.2 boot script
# (internal/provider/userdata.Build) execs it when present — baked
# images ship it for instant session start; the stock fallback boots
# without it (callbacks only) unless cloud-init installs it.
variable "solti_harness_url" {
  type    = string
  default = ""
}

source "googlecompute" "solti-worker" {
  project_id              = var.project
  region                  = var.region
  zone                    = var.zone
  machine_type            = var.machine_type
  image_name              = "${var.image_family}-${formatdate("20060102150405", timestamp())}"
  image_family            = var.image_family
  source_image_project_id = [var.source_image_project]
  source_image_family     = var.source_image_family
  disk_size               = 25
  # The bake build VM is reached via Identity-Aware Proxy only — no
  # external-IP firewall hole, no public port 22 (§7.2 hygiene).
  use_iap        = true
  ssh_username   = "ubuntu"
  # Spot build VM to keep bake cost at cents.
  spot           = true
}

build {
  sources = ["source.googlecompute.solti-worker"]

  provisioner "shell" {
    env = {
      DEBIAN_FRONTEND   = "noninteractive"
      SOLTIVM_INIT_URL  = var.soltivm_init_url
      SOLTIVM_HARNESS_URL = var.solti_harness_url
    }
    inline = [
      "sudo apt-get update -y",
      # Container runtime for the session container (§7.1).
      "sudo apt-get install -y --no-install-recommends docker.io python3 curl ca-certificates",
      "sudo systemctl enable --now docker",
      # soltivm-init preinstall (optional; empty URL = stock fallback).
      "if [ -n \"$SOLTIVM_INIT_URL\" ]; then sudo curl -fsSL \"$SOLTIVM_INIT_URL\" -o /usr/local/bin/soltivm-init && sudo chmod 0755 /usr/local/bin/soltivm-init; fi",
      # W11 agent harness preinstall (§7.5; empty URL = boot-script skip).
      "if [ -n \"$SOLTIVM_HARNESS_URL\" ]; then sudo curl -fsSL \"$SOLTIVM_HARNESS_URL\" -o /usr/local/bin/solti-harness && sudo chmod 0755 /usr/local/bin/solti-harness; fi",
      "sudo mkdir -p /etc/solti /run/solti && sudo chmod 700 /run/solti",
    ]
  }

  post-processor "manifest" {
    output = "packer-manifest-gcp.json"
  }
}
