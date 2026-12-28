---
title: "Introduction"
description: "What the Solti Scheduler is, how it is put together, and the concepts behind it."
sidebar_position: 1
slug: /introduction
---

# Introduction

Solti is a **self-hostable scheduler for AI agent sessions**: define a session template (prompt, system prompt, model provider/model, container image, env, timeout) and Solti provisions a spot VM **in your own cloud account**, runs the session container, tunnels it, streams it, and tears it down — with cron scheduling for recurring agent sessions (spec §1).

Start here:

- [Platform overview](/introduction/platform-overview) — what Solti is and where it fits.
- [Architecture](/introduction/architecture) — the control plane, data services, and the outbound-only worker tunnel.
- [Key concepts](/introduction/key-concepts) — session templates, agent sessions, cron agent sessions, workspaces, and `chat.jsonl`.
- [Migrating from v3](/introduction/migrating-from-v3) — what the open-source v4 removed.
