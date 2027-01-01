# Solti reference agent image

The **reference agent image** (`ghcr.io/trysolti/agent-image`) is the documented default session image when a session template omits `image` (spec §7.5). It is deliberately thin: a pinned [`pi`](https://github.com/earendil-works/pi-coding-agent) install with sane entrypoint defaults.

The **agent harness** (`solti-harness`, W11 §7.5) is *not* in this image — it runs on the worker VM (shipped in baked images and installable on stock via cloud-init). The container is an ordinary agent process: the harness runs it as its child, delivers the prompt via **stdin AND `SOLTI_PROMPT`**, streams stdout to the live viewer and `chat.jsonl`, and parses the agent's stream JSON (presets need **0 lines of config**).

## Build

```bash
docker build -t ghcr.io/trysolti/agent-image:latest deploy/agent-image
```

| Arg | Default | Meaning |
| --- | --- | --- |
| `PI_VERSION` | `1.5.2` | Pinned `@earendil-works/pi-coding-agent` release. Bump deliberately — the harness parses pi's `--mode json` stream verified against this pin. |

## Contract ladder

| Tier | Container requirement | Behavior |
| --- | --- | --- |
| 0 — generic stdio | any image | prompt on stdin + `SOLTI_PROMPT`; stdout → viewer + transcript with **estimated** usage |
| 1 — presets | nothing (known agent) | `pi`, Claude Code, `codex` — print-mode invocation + stream-json parsing with **measured** usage + image capture |
| 2 — in-container chat server | template `tier: "interactive"` + an image that speaks the Solti chat contract | full interactivity (multi-turn viewer chat mid-run) |

## Tier 2 — the shipped chat host

`host/` is the tier-2 chat host (spec §7.5, protocol_version 2). The
harness starts it for the reference image when a template sets
`tier: "interactive"` (invocation `node /opt/solti/host/host.mjs`) and
routes viewer chat records to its stdin; its stdout frames relay to
viewers and the authoritative `message.completed` records land in
`chat.jsonl` via the harness's single writer. Adapters:

- **pi** — the pinned SDK in-process (default; `SessionManager.continueRecent` resumes the workspace-persisted pi state for full-context turns).
- **claude** — `claude -p --output-format stream-json [--resume <id>]` per viewer message (session id from the first init event; needs the Claude Code CLI in the image).
- **codex** — `codex exec --json --skip-git-repo-check` / `codex exec resume <threadId> --json --skip-git-repo-check` per viewer message (needs the codex CLI in the image).

Selection: `SOLTI_TIER2_AGENT` env override, else pi SDK → claude → codex on PATH. Images that want another agent install the CLI and set `SOLTI_TIER2_AGENT`; other base images can run this host (or their own) if their entrypoint reacts to `SOLTI_TIER2=1`.

Detection: template `entrypoint[0]` basename (`pi` / `claude` / `codex`), then image name tokens, then the reference image default (`pi`). Template `entrypoint`/`args` (§6.3) are docker-style overrides — adapt the invocation, not the image.

## Related

- [Worker images](../deployment/worker-images) — baked/stock VM images and where the harness installs.
- [Session templates](../concepts/session-templates) — `image`, `entrypoint`, `args`.
