---
title: "Getting Started"
description: "Install Solti, run your first agent session, and schedule your first cron session."
sidebar_position: 1
slug: /getting-started
---

# Getting Started

Three paths, pick per situation:

- [Quickstart (docker-compose)](/getting-started/quickstart) — single-node stack with built-in Postgres, Redis, object store, and registry. First-boot bootstrap, login, first agent session.
- [Install with Helm](/getting-started/helm) — the autoscaling chart on Kubernetes, with built-in stateful services you can swap for external ones.
- [Your first cron session](/getting-started/first-cron-session) — a timezone-aware schedule with concurrency policies and transcripts.

Both install paths use the [declarative first-boot bootstrap](/configuration/auth-and-keys#first-boot-bootstrap): the initial user, org, and project are created automatically at API startup (spec §5).
