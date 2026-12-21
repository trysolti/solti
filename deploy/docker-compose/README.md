# deploy/docker-compose

Single-node docker-compose stack (solti-oss spec §10.1): api, scheduler,
session-gateway, dashboard, postgres 18, minio, redis, registry:2.

**Status: placeholder — W4 (packaging) owns this file.** The compose
stack, `.env` with the full `SOLTI_*` contract (including the §5
bootstrap block), and healthchecks are delivered by W4 and gated by
G-PACK. Do not ship this directory to users before W4.
