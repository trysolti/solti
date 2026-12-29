/* How it works — the session lifecycle from the spec: template → provision →
   tunnel + viewer → teardown; cron repeats on a schedule. Tight bodies,
   concrete nouns only. */
const STEPS = [
  {
    title: "Define a template",
    body: "Prompt, model, image, env, timeout. Declared once, reused everywhere.",
  },
  {
    title: "Provision a spot VM",
    body: "In your own cloud account, with host-attached IAM and zero stored keys.",
  },
  {
    title: "Watch it live",
    body: "The container dials the gateway over outbound-only WSS. No inbound ports.",
  },
  {
    title: "Teardown, then repeat",
    body: "Teardown frees the VM after the final turn. Cron sessions repeat on tz-aware schedules.",
  },
] as const;

export function HowItWorks() {
  return (
    <section className="section section-how">
      <div className="shell">
        <div className="section-head">
          <h2>How it works</h2>
          <p className="lead">Provision, run, watch, tear down, repeat.</p>
        </div>
        <div className="steps">
          {STEPS.map((s, i) => (
            <div className="card float step" key={s.title}>
              <span className="label mono step-label">Step {i + 1}</span>
              <h3>{s.title}</h3>
              <p>{s.body}</p>
            </div>
          ))}
        </div>
      </div>
    </section>
  );
}
