# Solti reference agent image

The **reference agent image** (`ghcr.io/solti-oss/agent-image`) is the documented default session image when a session template omits `image` (spec §7.5). It is deliberately thin: a pinned [`pi`](https://github.com/earendil-works/pi-coding-agent) install with sane entrypoint defaults.

The **agent harness** (`solti-harness`, W11 §7.5) is *not* in this image — it runs on the worker VM (shipped in baked images and installable on stock via cloud-init). The container is an ordinary agent process: the harness runs it as its child, delivers the prompt via **stdin AND `SOLTI_PROMPT`**, streams stdout to the live viewer and `chat.jsonl`, and parses the agent's stream JSON (presets need **0 lines of config**).

## Build

```bash
docker build -t ghcr.io/solti-oss/agent-image:latest deploy/agent-image
```

| Arg | Default | Meaning |
| --- | --- | --- |
| `PI_VERSION` | `1.5.2` | Pinned `@earendil-works/pi-coding-agent` release. Bump deliberately — the harness parses pi's `--mode json` stream verified against this pin. |

## Contract ladder

| Tier | Container requirement | Behavior |
| --- | --- | --- |
| 0 — generic stdio | any image | prompt on stdin + `SOLTI_PROMPT`; stdout → viewer + transcript with **estimated** usage |
| 1 — presets | nothing (known agent) | `pi`, Claude Code, `codex` — print-mode invocation + stream-json parsing with **measured** usage + image capture |
| 2 — in-container chat server | opt-in (later workstream) | full interactivity |

Detection: template `entrypoint[0]` basename (`pi` / `claude` / `codex`), then image name tokens, then the reference image default (`pi`). Template `entrypoint`/`args` (§6.3) are docker-style overrides — adapt the invocation, not the image.

## Related

- [Worker images](../deployment/worker-images) — baked/stock VM images and where the harness installs.
- [Session templates](../concepts/session-templates) — `image`, `entrypoint`, `args`.
