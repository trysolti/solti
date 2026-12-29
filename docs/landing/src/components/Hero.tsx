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

/* Owner-confirmed hero copy — set exactly, no pill above the headline, no
   accent em. The mono line sits under the terminal as a figure caption. */
export function Hero() {
  return (
    <section className="hero">
      <div className="shell">
        <h1>Agents that run while you sleep</h1>
        <p className="tagline">
          Scheduled sessions in your cloud, finished before your morning coffee.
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
        <p className="label mono hero-note">Spot VMs in your own cloud · GCP · AWS · Azure</p>
      </div>
    </section>
  );
}
