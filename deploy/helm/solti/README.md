# solti Helm chart (solti-oss spec §10.2, decision B-4)

Single chart shipping the full §2 topology: api / scheduler /
session-gateway / dashboard + built-in **Postgres 18 / Redis /
objectstore (rustfs|minio) / registry:2** sub-templates, each
switchable to external services (`*.external.*`, the
existingCloudServices mode), HPAs per §10.2 (api 1→5, scheduler 1→3,
session-gateway 1→5; CPU 70% + optional tunnel-count Pods metric), the
§10.2 Redis Pub/Sub tunnel bridging, and the §5 declarative first-boot
bootstrap (Secret + Job writing /data/bootstrap-result.json to a PVC
mounted read-only into api pods).

## Install

```sh
helm install solti deploy/helm/solti -n solti --create-namespace \
  --set ingress.host=solti.example.com \
  --set deployment.cloud=gcp --set deployment.region=us-central1 \
  --set deployment.project_id=my-project \
  --set bootstrap.user_password='…'
```

Fresh installs: the bootstrap Job applies the §5 declaration (1 user /
1 org / 1 project, optional generated sk_ key) before the dashboards
matter; the api pods re-run the same declaration at startup and the
§5.2 digest guard makes that a no-op. Login with
`bootstrap.user_email` / `bootstrap.user_password`; the dashboard's
§5.3 auto-redirect lands on `/org/{orgId}/project/{projectId}`.

## External-service switches (existingCloudServices)

```yaml
postgres:   { builtin: {enabled: false}, external: {enabled: true, host: …, password: …} }
redis:      { builtin: {enabled: false}, external: {enabled: true, addr: redis://…} }
objectstore:{ builtin: {enabled: false}, external: {enabled: true, endpoint: https://…, access_key: …, secret_key: …} }
registry2:  { builtin: {enabled: false}, external: {enabled: true, endpoint: https://…} }
```

Secrets referenced by name (`existing_password_secret`) are supported
for the bootstrap and postgres passwords; everything else is generated
into the release Secret (`<release>` — jwt-secret, secrets-key,
credentials) and reused across upgrades via lookup.

## Probes / resources / scaling

Every workload carries readiness+liveness probes (§12) and resource
requests (HPA needs requests for CPU utilization). HPA bounds live
under `components.*.{minReplicas,maxReplicas}`; set
`components.sessionGateway.tunnelMetric: true` to add the §10.2
optional tunnel-count Pods metric (`solti_gateway_workers` via
prometheus-adapter).

## G-PACK proof

`tools/k3s-e2e.sh` runs the whole §13 G-PACK acceptance on a throwaway
k3d cluster (k3s-in-docker): build+import images → `helm install -f
values-ci.yaml` (built-in mode, no cloud) → bootstrap Job → pods Ready
→ login + §5.3 redirect precondition → agent session via the fake
provider → HPA scale-up under load and scale-down after → §10.2
cross-pod tunnel bridge (wsprobe: viewer WS on gateway pod A reaches
the worker tunnel on pod B through `gw:tunnel:{session}`) → teardown.

## Notes

- Scheduler replicas are safe by construction (§8: SKIP LOCKED claim +
  Redis locks/cooldowns); replicas come from the HPA.
- The built-in registry:2 runs in pull-through proxy mode (read-only
  upstream); pushes need an external registry (`registry.provider: oci`).
- The bundled objectstore defaults to `rustfs/rustfs` (minio/minio was
  stripped from Docker Hub upstream; `SOLTI_BUILTIN_STORE_IMAGE`-equivalent
  `objectstore.builtin.image` switches it back).
- The gateway pods are stateless and scale horizontally; the bridge
  keeps frames flowing across pods.
