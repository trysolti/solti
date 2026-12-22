# solti worker image — Azure (solti-oss spec §7.4, decision B-3).
#
# Authenticates with the operator's Azure CLI login / managed identity
# (no stored keys). Build VM hygiene: packer reaches the build VM over
# its temporary NIC; production bakes must route that through a private
# path (Bastion/VNet) so no public SSH port exists anywhere (§7.2).
# The source image is the Canonical Ubuntu 24.04 URN (§7.4 stock).

packer {
  required_version = ">= 1.9.0"
}

variable "resource_group" {
  type        = string
  description = "Bake resource group (from deployment.vm.azure_resource_group)"
}

variable "location" {
  type        = string
  description = "Bake region (from deployment.region)"
}

variable "image_family" {
  type        = string
  description = "Produced image definition (default solti-worker-1)"
}

variable "vm_size" {
  type    = string
  default = "Standard_D2s_v3"
}

source "azure-arm" "solti-worker" {
  resource_group_name               = var.resource_group
  location                          = var.location
  image_publisher                   = "Canonical"
  image_offer                       = "ubuntu-24_04-lts" # §7.4 stock Ubuntu 24.04
  image_sku                         = "server"
  vm_size                           = var.vm_size
  managed_image_name                = "${var.image_family}-{{timestamp}}"
  managed_image_resource_group_name = var.resource_group
  use_azure_cli_auth                = true # Host-IAM path; no stored keys
  ssh_pty                           = true
}

build {
  sources = ["source.azure-arm.solti-worker"]

  provisioner "shell" {
    inline = [
      # §7.4 worker base marker (runtime truth = userdata.Build).
      "echo 'solti azure worker image baked (family: ${var.image_family})' > /etc/solti-image",
    ]
  }
}
