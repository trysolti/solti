# deploy/helm/solti

Autoscaling Helm chart (solti-oss spec §10.2): built-in Postgres 18 /
Redis / MinIO / registry:2 defaults, external switches, HPA, Redis
Pub/Sub tunnel bridging, bootstrap Secret + bootstrap-result volume.

**Status: placeholder — W4 (packaging) owns this chart.** Gated by
G-PACK (k3s e2e incl. HPA scale-up and cross-pod tunnel bridging).
