# solti reference agent image (solti-oss spec §7.5) — the documented
# default session image when a template omits `image`. Thin by design:
# the W11 agent harness (which speaks the entire worker plane — §7.2
# bootstrap, §7.3 tunnel + callbacks, chat.jsonl, workspace sync) runs
# on the VM, NOT in this container; the container is an ordinary agent
# (contract ladder tier 1: presets need 0 lines of config).
#
# Build:  docker build -t ghcr.io/solti-oss/agent-image:latest deploy/agent-image
# Pin:    PI_VERSION (default matches the tested pi release).

FROM node:22-bookworm-slim

# Pinned pi release (@earendil-works/pi-coding-agent). Bump deliberately;
# the harness parses pi's --mode json stream (verified against this pin)
# and the tier-2 host's SDK adapter targets this surface.
ARG PI_VERSION=1.5.2

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && npm install -g --silent "@earendil-works/pi-coding-agent@${PI_VERSION}" \
    && npm cache clean --force

# Solti tier-2 chat host (§7.5 contract ladder tier 2): the in-container
# process viewer chat records route to when a template opts in with
# `tier: "interactive"` (the harness sets SOLTI_TIER2=1 and invokes this
# host for the reference image; stdin stays open for the whole run).
# Zero runtime deps — plain ESM on the base node image.
COPY host/ /opt/solti/host/

# Sessions work in the harness-mounted workspace volume (§7.1).
WORKDIR /workspace

# Sane entrypoint defaults: the pi preset detection (internal/harness
# DetectPreset) keys off this ENTRYPOINT; template `entrypoint`/`args`
# (§6.3) override it docker-style when a session needs a different
# invocation. The harness delivers the prompt via stdin AND
# SOLTI_PROMPT; print-mode flags come from the preset, not the image.
ENTRYPOINT ["pi"]
