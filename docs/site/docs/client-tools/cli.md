---
title: "CLI (solti)"
description: "Install from source, PKCE login with browser approval, solti cron commands, and solti bake-image."
sidebar_position: 2
---

# CLI (`solti`)

The `solti` CLI (Go, module `github.com/solti-oss/solti`) covers login, cron agent session management, and worker-image baking. Check the installed version with `solti version`.

## Install

From source (Go ≥ 1.27):

```bash
go install github.com/solti-oss/solti/cli/cmd/solti@latest
```

Prebuilt binaries and package-manager taps are pending the first release; there is no Homebrew/npm formula today.

## Environment

| Variable | Purpose |
| --- | --- |
| `SOLTI_API_URL` | Default API URL for `solti login` (e.g. `http://localhost:8080`). |
| `SOLTI_CONFIG` | Default config path for `solti bake-image`. |

## Login

```bash
export SOLTI_API_URL=http://localhost:8080
solti login                # --api-url URL overrides the env var
solti logout               # removes keychain entry + credential file
```

The flow is PKCE (S256) against `solti-api` (spec §4):

1. The CLI listens on `127.0.0.1:<random free port>` and opens your browser at the API's `/auth/cli/start` endpoint with a code challenge and state.
2. **You approve the request in the dashboard** (the approval endpoint is `POST /v1/auth/cli/approve`, authenticated by your browser session); the API mints a single-use code.
3. The browser redirects to the CLI's loopback callback (`/callback?code=…&state=…`); the CLI validates the state.
4. The CLI exchanges code + PKCE verifier for a token pair at `POST /auth/cli/token`.

Tokens persist in the **OS keychain** (0600 credential file fallback). The whole flow times out after 5 minutes.

## Cron agent sessions

All cron subcommands accept `--org ID` / `--project ID` scope overrides (default: your first org/project) and `--json` for raw JSON output. They wrap the §9.3 REST surface.

```bash
# Create a cron agent session
solti cron add \
  --name nightly-digest \
  --schedule "0 3 * * *" \       # 5-field cron expression (required)
  --tz Europe/Berlin \           # IANA timezone (default UTC)
  --prompt "Compile a nightly summary." \  # required
  --image alpine:latest \        # worker image ref
  --timeout 3600 \               # seconds (default 3600)
  --policy forbid \              # forbid | allow | replace (default forbid)
  --workspace ephemeral \        # ephemeral | persistent (default ephemeral)
  --webhook https://hooks.example.com/digest \
  --env FOO=bar                  # session env, repeatable

solti cron list                 # list the project's cron sessions
solti cron show nightly-digest  # show one cron session
solti cron trigger nightly-digest  # trigger a run now (§9.1 policies)
solti cron runs nightly-digest  # list runs
solti cron pause nightly-digest # pause the schedule
solti cron resume nightly-digest
solti cron rm nightly-digest    # delete (disable + cancel active runs)
```

Semantics of schedules, policies, and transcripts: [Cron agent sessions](../concepts/cron-agent-sessions).

## Bake an image

```bash
solti bake-image \
  --cloud gcp \        # gcp | aws | azure (default: deployment.cloud)
  --region us-central1 \  # default: deployment.region
  --config /etc/solti/config.yaml \  # or SOLTI_CONFIG
  --family solti-worker-1 \          # image family (default solti-worker-1)
  --var key=val \                    # extra packer var, repeatable
  --pin                              # record the ref in ~/.solti/image-pin.json
```

Runs the Packer template for the target cloud with host-attached IAM credentials and prints the produced image ref. Details: [Worker images](../deployment/worker-images).

## What the CLI does not do (yet)

Session *creation* is a REST/dashboard operation today — the CLI exposes cron management but no `solti session run` command. Create one-off agent sessions via the dashboard or the API ([Quickstart](../getting-started/quickstart#4-create-and-run-your-first-agent-session)).
