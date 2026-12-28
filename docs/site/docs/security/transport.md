---
title: "Transport"
description: "The WSS tunnel and viewer relay, cross-pod bridging, and HMAC-signed internal calls."
sidebar_position: 4
---

# Transport

## Worker tunnel (WSS)

`solti-session-gateway` exposes two WebSocket endpoints (spec §7.3):

- `wss://…/tunnel` — the **worker** side. The session VM connects **outbound**; no inbound ports exist on the worker.
- `wss://…/view` — the **human viewer** side (dashboard or a direct viewer client). Frames are relayed between viewers and the session process.

The worker's join token arrives in the [bootstrap bundle](../concepts/vm-lifecycle#2-one-time-vm-token-bootstrap); the gateway's public URL is configured as `gateway.public_ws_url` and baked into user-data (`SOLTI_GATEWAY_PUBLIC_WS_URL` in the compose stack).

## Cross-pod bridging

Multi-pod deployments (the [Helm chart](../deployment/helm)) make viewer/worker connections sticky to **any** gateway pod; frames for session *S* are relayed via the Redis Pub/Sub channel `gw:tunnel:{S}`, so any pod can serve either side (spec §10.2). Single-node Compose deployments use the same gateway for both sides.

## Signed internal calls

Machine-to-machine endpoints are HMAC-verified, not JWT/`sk_`-authenticated:

| Call | Signature |
| --- | ---|
| Gateway → API cron prompt auto-dispatch lookup (`POST /internal/tunnel/dispatch`, §9.1) | `X-Solti-Gateway-Signature` over the raw body, keyed by the shared `SOLTI_JWT_SECRET` |
| Cron completion webhooks (§9.1) | `X-Solti-Signature: sha256=<hex>` over the raw body, keyed by the per-cron-session `webhook_secret` |
| VM lifecycle callbacks (`POST /internal/vm/start|heartbeat|finish|logs|metrics`, §7.2) | VM/callback-token auth |

## TLS and origins

- TLS is terminated at your ingress/LB (§12); the compose stack keeps API, dashboard, and gateway **same-origin** behind one nginx, and the Helm ingress does the same for one hostname.
- CORS is locked to the dashboard origin in self-host mode (§12).
- Loopback-only constraints on the [CLI PKCE flow](../configuration/auth-and-keys#cli-login-pkce): redirect URIs must be `http://127.0.0.1:*`, `http://localhost:*`, `http://[::1]:*`, or a `solti://` deep link.

## What travels where

| Payload | Path | Protection |
| ---| ---| ---|
| Bootstrap bundle (image ref, prompt/env, presigned URLs, tunnel token) | VM → API over HTTPS | One-time 15-min VM token, bound to the observed VM id (§7.2) |
| Session frames | VM ↔ gateway ↔ viewer over WSS | Tunnel join token; outbound-only posture |
| Logs/metrics/heartbeats | VM → API (`/internal/vm/*`) | VM callback tokens |
| Transcripts | API → storage provider | Presigned URLs; Host-IAM on external buckets |
