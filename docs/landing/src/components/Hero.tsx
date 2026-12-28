import { LINKS } from "./Header";

/* Quickstart lines are the real install path from deploy/docker-compose/README.md
   and the docker-compose.yaml header (SOLTI_DEPLOYMENT_CLOUD=gcp|aws|azure
   selects the single cloud; credentials come from host-attached IAM, never
   stored keys). */
const QUICKSTART = [
  { kind: "cmd", text: "git clone https://github.com/solti-oss/solti" },
  { kind: "cmd", text: "cd solti/deploy/docker-compose" },
  { kind: "cmd", text: "docker compose up -d --build" },
  { kind: "comment", text: "# single cloud: set SOLTI_DEPLOYMENT_CLOUD=gcp|aws|azure in .env" },
  { kind: "cmd", text: "open http://localhost:8080" },
] as const;

export function Hero() {
  return (
    <section className="hero">
      <div className="shell">
        <span className="chip neutral">
          <span className="dot" style={{ background: "var(--cap-good)" }} /> spot VMs in your own cloud · GCP · AWS · Azure
        </span>
        <h1>
          Kubernetes Jobs + CronJobs for agent sessions,{" "}
          <em style={{ color: "var(--accent)", fontStyle: "normal" }}>without the cluster</em>
        </h1>
        <p className="tagline">
          Define a session template — prompt, model, container image, env, timeout — and Solti provisions a spot VM in your own
          cloud account, runs the session container, tunnels it, streams it, and tears it down. Cron agent sessions repeat it on
          tz-aware schedules with concurrency policies and idle-kill.
        </p>
        <div className="hero-cta">
          <a className="btn primary" href="https://docs.solti.run/getting-started/quickstart/" target="_blank" rel="noreferrer">
            Quickstart →
          </a>
          <a className="btn" href={LINKS.github} target="_blank" rel="noreferrer">
            GitHub
          </a>
        </div>
        <div className="terminal" id="quickstart">
          <div className="terminal-bar" aria-hidden="true">
            <span className="light" />
            <span className="light" />
            <span className="light" />
            <span className="label terminal-title mono">docker-compose quickstart</span>
          </div>
          <pre className="terminal-body mono">
            {QUICKSTART.map((l) => (
              <div className="line" key={l.text}>
                {l.kind === "cmd" ? (
                  <>
                    <span className="prompt">$ </span>
                    <span className="cmd">{l.text}</span>
                  </>
                ) : (
                  <span className="comment">{l.text}</span>
                )}
              </div>
            ))}
          </pre>
        </div>
      </div>
    </section>
  );
}
