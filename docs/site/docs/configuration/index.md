---
title: "Configuration"
description: "The config.yaml reference, SOLTI_ environment overrides, and the built-in auth/key model."
sidebar_position: 1
slug: /configuration
---

# Configuration

The control plane (`solti-api`, `solti-scheduler`, and the CLI's `bake-image`) is configured by a single YAML file — `--config /etc/solti/config.yaml` — and every key is overridable by `SOLTI_` environment variables (spec §3.1).

- [Config file reference](/configuration/config-file) — every key that exists in `internal/config/config.go`, with defaults and boot fail-fast rules.
- [Env overrides](/configuration/env-overrides) — the `SOLTI_` upper-snake convention and a complete list of names parsed by the code.
- [Auth and keys](/configuration/auth-and-keys) — argon2id passwords, `sk_` API keys, JWTs, CLI PKCE, and the first-boot bootstrap.
