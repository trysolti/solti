/* Feature grid — grounded in the v4 product facts: own-cloud spot VMs with
   host-attached IAM (B-3), session templates, cron agent sessions with
   skip-if-busy concurrency, the outbound-only WSS gateway, the built-in
   single-node store + registry (§3.3/§3.4), and per-session ESTIMATED cost
   (v4 stripped all SaaS billing). Copy rule: title <= 4 words, body <= 18
   words, concrete facts only. */
const FEATURES = [
  {
    title: "Own-cloud spot VMs",
    body: "Sessions run on spot VMs in your own GCP, AWS or Azure account. Host-attached IAM, zero stored keys.",
  },
  {
    title: "Session templates",
    body: "Prompt, model, container image, env, timeout: declared once, reused as a repeatable job spec.",
  },
  {
    title: "Cron agent sessions",
    body: "Timezone-aware schedules with concurrency policies, skip-if-busy, idle-kill and teardown.",
  },
  {
    title: "Live session viewer",
    body: "VMs dial home over an outbound-only WSS gateway. Watch sessions stream without opening inbound ports.",
  },
  {
    title: "Built-in storage + registry",
    body: "One compose stack ships an S3-compatible store and an OCI registry. No external services.",
  },
  {
    title: "Per-session estimated cost",
    body: "Every session shows an estimated cloud cost from its VM usage. Estimates only, no billing.",
  },
] as const;

export function Features() {
  return (
    <section className="section section-features">
      <div className="shell">
        <div className="section-head">
          <h2>Everything a session needs</h2>
          <p className="lead">
            One scheduler, one cloud per deployment, one compose stack. Solti owns the lifecycle; you own the account.
          </p>
        </div>
        <div className="feature-grid">
          {FEATURES.map((f) => (
            <div className="card float feature-card" key={f.title}>
              <h3>{f.title}</h3>
              <p>{f.body}</p>
            </div>
          ))}
        </div>
      </div>
    </section>
  );
}
