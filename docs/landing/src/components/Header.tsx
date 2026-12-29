import { ThemeToggle } from "./ThemeToggle";

export const LINKS = {
  docs: "https://docs.solti.run",
  apiReference: "https://api.docs.solti.run",
  github: "https://github.com/solti-oss/solti",
  scarcity: "https://scarcity.solti.run",
  company: "https://solti.company",
} as const;

export function Header() {
  return (
    <header className="site-header">
      <div className="shell header-row">
        <a className="brand" href="/" aria-label="solti home">
          <img className="brand-mark" src="/solti-mark.svg" alt="" width={13} height={18} />
          <span className="brand-name mono">solti</span>
        </a>
        <nav className="site-nav" aria-label="Main">
          <a href={LINKS.docs} target="_blank" rel="noreferrer">
            Docs
          </a>
          <a href={LINKS.apiReference} target="_blank" rel="noreferrer">
            API Reference
          </a>
          <a href={LINKS.github} target="_blank" rel="noreferrer">
            GitHub
          </a>
        </nav>
        <div className="header-actions">
          <ThemeToggle />
          <a className="btn primary" href="#quickstart">
            Get Started
          </a>
        </div>
      </div>
    </header>
  );
}
