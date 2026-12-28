---
title: "Deployment"
description: "Run the control plane: docker-compose single node, the Helm chart, and worker VM images."
sidebar_position: 1
slug: /deployment
---

# Deployment

Two supported ways to run the control plane, plus how worker VM images are built:

- [Docker Compose reference](/deployment/docker-compose) — single-node stack, every service and `SOLTI_*` variable, external-service switches.
- [Helm reference](/deployment/helm) — the autoscaling chart, built-in vs external stateful services, ingress, bootstrap Job.
- [Worker images](/deployment/worker-images) — Packer templates for baked images and the stock Ubuntu 24.04 fallback.
