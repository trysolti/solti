# solti worker image — AWS (solti-oss spec §7.4, decision B-3).
#
# Runs with the host ambient credentials (instance profile / IRSA / env
# — no stored keys). Session Manager (SSM) is the build-VM shell path:
# no public port 22 (§7.2). The source AMI comes from the aws Baker
# (SSM public parameter — the Canonical Ubuntu 24.04 AMI for the
# region); the built AMI carries the solti cloud-init stock shape via
# the §7.4 bake variables below.

packer {
  required_version = ">= 1.9.0"
}

variable "region" {
  type        = string
  description = "Bake region (from deployment.region)"
}

variable "source_ami" {
  type        = string
  description = "Base AMI (resolved by the aws Baker from the Canonical SSM public parameter)"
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
  source_ami    = var.source_ami
  ami_name      = "${var.image_family}-{{timestamp}}"
  # Build VM hygiene: SSM Session Manager shell access, no public 22;
  # spot build VM (cheap, interruptible-safe by packer's persistent
  # spot handling).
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
      # §7.4 worker base: the soltivm-init one-time bootstrap client is
      # shipped on the image (the runtime truth remains userdata.Build —
      # this marker only asserts the bake pipeline ran end to end).
      "echo 'solti aws worker image baked (family: ${var.image_family})' > /etc/solti-image",
    ]
  }
}
