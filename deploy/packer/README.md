# deploy/packer

`solti bake-image` Packer templates (solti-oss spec §7.4):
gcp.pkr.hcl, aws.pkr.hcl, azure.pkr.hcl — install the pinned agent
runtime + soltivm-init + container runtime, producing image family
`solti-worker-<semver>` in the user's own cloud account via Host-IAM
credentials (no stored cloud keys).

**Status: placeholder — W3 (provider/adapter layer) owns these
templates.** The `stock` fallback uses stock Ubuntu 24.04 LTS images
with a cloud-init first-boot install.
