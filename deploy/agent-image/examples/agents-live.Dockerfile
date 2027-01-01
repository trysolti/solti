# Live-legs variant of the reference agent image: pi + Claude Code +
# Codex CLIs on the same node base, for the G-HARNESS claude/codex live
# legs (internal/harness/live_agents_test.go) and any template that
# wants a multi-agent image. Same contract as the reference image: the
# harness delivers the prompt via stdin + SOLTI_PROMPT; presets supply
# print-mode flags; SOLTI_TIER2_AGENT picks the tier-2 chat adapter.
#
# Build (from the repo root):
#   docker build -f deploy/agent-image/examples/agents-live.Dockerfile \
#     -t solti-agents-live:1.0 deploy/agent-image
FROM node:22-bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && npm install -g --silent \
      "@earendil-works/pi-coding-agent@1.5.2" \
      "@anthropic-ai/claude-code@latest" \
      "@openai/codex@latest" \
    && npm cache clean --force

COPY host/ /opt/solti/host/

WORKDIR /workspace

# Same default as the reference image; session templates override the
# entrypoint per agent (claude / codex / pi).
ENTRYPOINT ["pi"]
