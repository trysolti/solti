import { LINKS } from "./Header";

export function Footer() {
  return (
    <footer className="site-footer">
      <div className="shell footer-row">
        <div className="footer-brand">
          <a className="brand" href="/" aria-label="solti home">
            <img className="brand-mark" src="/solti-mark.svg" alt="" width={13} height={18} />
            <span className="brand-name mono">solti</span>
          </a>
          <span className="footer-note">Apache-2.0 / MIT · self-hostable scheduler for AI agent sessions</span>
          <span className="footer-note">
            Cloud &amp; model price intelligence:{" "}
            <a href={LINKS.scarcity} target="_blank" rel="noreferrer">
              Scarcity
            </a>
          </span>
        </div>
        <nav className="footer-links" aria-label="Footer">
          <a href={LINKS.docs} target="_blank" rel="noreferrer">
            Docs
          </a>
          <a href={LINKS.apiReference} target="_blank" rel="noreferrer">
            API Reference
          </a>
          <a href={LINKS.github} target="_blank" rel="noreferrer">
            GitHub
          </a>
          <a href={LINKS.company} target="_blank" rel="noreferrer">
            solti.company
          </a>
        </nav>
      </div>
    </footer>
  );
}
