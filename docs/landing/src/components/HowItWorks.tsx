/* How it works — the session lifecycle from the spec: template → provision →
   tunnel + viewer → teardown; cron repeats on a schedule. */
const STEPS = [
  {
    title: "Define a template",
    body: "Prompt, system prompt, model provider/model, container image, env and timeout — declared once, reused everywhere.",
  },
  {
    title: "Solti provisions a spot VM",
    body: "A spot VM is provisioned in your own cloud account (single cloud per deployment, host-attached IAM — zero stored keys).",
  },
  {
    title: "Tunnel + live viewer",
    body: "The session container dials the gateway over outbound-only WSS; you watch the run live in the built-in viewer.",
  },
  {
    title: "Teardown — or repeat on cron",
    body: "Post-turn teardown frees the VM and the spend. Cron agent sessions repeat the whole cycle on tz-aware schedules.",
  },
] as const;

export function HowItWorks() {
  return (
    <section className="section section-how">
      <div className="shell">
        <div className="section-head">
          <h2>How it works</h2>
          <p className="lead">Jobs and CronJobs semantics for agent sessions — provision, run, watch, tear down, repeat.</p>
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
