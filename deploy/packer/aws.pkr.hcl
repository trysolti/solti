# solti worker image — AWS (solti-oss spec §7.4, decision B-3).
#
# Placeholder contract for the aws provider pass (G-PROV: aws is
# exercised via contract tests until its live pass). Runs with the host
# instance profile / IRSA ambient credentials — no stored keys. Session
# Manager (SSM) is the build-VM shell path: no public port 22 (§7.2).

packer {
  required_version = ">= 1.9.0"
}

variable "region" {
  type        = string
  description = "Bake region (from deployment.region)"
}

variable "image_family" {
  type        = string
  description = "Produced AMI name prefix (default solti-worker-1)"
}

variable "instance_type" {
  type    = string
  default = "t3.small"
}

source "amazon-ebs" "solti-worker" {
  region        = var.region
  instance_type = var.instance_type
  # §7.4: stock Ubuntu 24.04 base, resolved per region via SSM at bake
  # time by the aws provider pass; the alias below is the placeholder.
  ami_name      = "${var.image_family}-{{timestamp}}"
  ssh_username  = "ubuntu"
  ssh_interface = "session_manager"
  spot_instance_options {
    spot_type = "persistent"
  }
}

build {
  sources = ["source.amazon-ebs.solti-worker"]

  provisioner "shell" {
    inline = [
      "echo 'solti aws bake: implemented with the aws provider pass (G-PROV contract-test stub until then)'",
    ]
  }
}
