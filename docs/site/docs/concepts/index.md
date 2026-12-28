---
title: "Concepts"
description: "Deep dives: session templates, VM lifecycle, single-cloud IAM, storage, cron sessions, and cost estimation."
sidebar_position: 1
slug: /concepts
---

# Concepts

The mechanics behind the scheduler, grounded in the v4 implementation:

- [Session templates](/concepts/session-templates) — the declarative payload behind every session.
- [VM lifecycle](/concepts/vm-lifecycle) — provision → one-time token bootstrap → session container → idle-kill → teardown.
- [Single-cloud IAM](/concepts/single-cloud-iam) — exactly one cloud per deployment, host-attached identity only.
- [Storage and registry](/concepts/storage-and-registry) — builtin vs external providers, worker images, and `solti bake-image`.
- [Cron agent sessions](/concepts/cron-agent-sessions) — schedules, concurrency policies, auto-dispatch, transcripts, webhooks.
- [Cost estimation](/concepts/cost-estimation) — per-session estimated cost. Estimation only, never billing.
