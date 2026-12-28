/* Feature grid — grounded in the v4 product facts: own-cloud spot VMs with
   host-attached IAM (B-3), session templates, cron agent sessions, the
   outbound-only WSS gateway, the built-in single-node store + registry
   (§3.3/§3.4), and per-session ESTIMATED cost (v4 stripped all SaaS billing). */
const FEATURES = [
  {
    icon: "🖥️",
    title: "Own-cloud spot VMs",
    body: "Every session runs on a spot VM provisioned in your own GCP, AWS or Azure account — host-attached IAM only, zero stored cloud keys.",
  },
  {
    icon: "📝",
    title: "Session templates",
    body: "Declare a prompt, system prompt, model provider/model, container image, env and timeout once — Solti turns it into a repeatable job spec.",
  },
  {
    icon: "⏰",
    title: "Cron agent sessions",
    body: "Recurring schedules that are timezone-aware, with concurrency policies, idle-kill, and teardown after the final turn.",
  },
  {
    icon: "📺",
    title: "Live viewer",
    body: "VMs dial home over an outbound-only WSS session gateway — watch sessions stream live without opening a single inbound port.",
  },
  {
    icon: "📦",
    title: "Built-in storage + registry",
    body: "The single-node docker-compose stack ships an S3-compatible store (MinIO/RustFS) and an OCI registry — no external services required.",
  },
  {
    icon: "💸",
    title: "Per-session estimated cost",
    body: "Every session surfaces an estimated cloud cost from its VM usage. Estimates only — no billing, no payments, your account stays yours.",
  },
] as const;

export function Features() {
  return (
    <section className="section">
      <div className="shell">
        <div className="section-head">
          <h2>Everything a session needs, nothing it doesn't</h2>
          <p className="lead">
            One scheduler, one cloud per deployment, one compose stack. Solti owns the lifecycle end to end — you own the account.
          </p>
        </div>
        <div className="feature-grid">
          {FEATURES.map((f) => (
            <div className="card float feature-card" key={f.title}>
              <h3>
                <span aria-hidden="true">{f.icon}</span> {f.title}
              </h3>
              <p>{f.body}</p>
            </div>
          ))}
        </div>
      </div>
    </section>
  );
}
