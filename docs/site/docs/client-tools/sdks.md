---
title: "SDKs"
description: "Go SDK (github.com/solti-oss/solti-sdk-go); TypeScript and Python SDKs are not yet implemented."
sidebar_position: 3
---

# SDKs

The monorepo ships client SDKs under `sdks/`. They are versioned and released independently of the core.

## Go

Module: **`github.com/solti-oss/solti-sdk-go`** (package `solti`).

```bash
go get github.com/solti-oss/solti-sdk-go
```

```go
package main

import "github.com/solti-oss/solti-sdk-go/solti"

func main() {
    client, err := solti.New("https://solti.example.com")
    if err != nil {
        panic(err)
    }
    _ = client.WithToken("sk_...") // or a Bearer JWT (spec §4)
}
```

- `solti.New(baseURL)` builds a client (30 s default HTTP timeout).
- `client.WithToken(token)` returns a copy authenticated with either a Bearer JWT or an `sk_` API key, sent as `Authorization: Bearer <token>`.
- Endpoint coverage (agent sessions, cron sessions) lands with the SDK workstream; the client shell above is what exists today.

## TypeScript

**Pending.** `sdks/ts` is a skeleton — SDK generation lands with the packaging/SDK workstream once the REST contract stabilizes. Nothing is published from that directory yet.

## Python

**Pending.** `sdks/python` is a skeleton — same status as the TypeScript SDK; do not expect a package on any index yet.

## Until SDKs land

Call the REST API directly: every `/v1` route accepts `Authorization: Bearer sk_...` or a JWT — see the [API Reference](https://api.docs.solti.run) and the endpoint lists in [Cron agent sessions](../concepts/cron-agent-sessions#rest-surface-spec-93).
