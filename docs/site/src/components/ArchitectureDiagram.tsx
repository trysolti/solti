import React from "react";

// Static SVG diagram of the Solti runtime topology: control plane + data
// services, the single worker VM per session, and the viewer path. The
// worker talks to the control plane strictly outbound (spec §7.2/§7.3).
export default function ArchitectureDiagram(): React.JSX.Element {
  return (
    <svg
      viewBox="0 0 960 480"
      role="img"
      aria-label="Solti architecture: control plane services and data stores, one worker VM per agent session reached via an outbound-only tunnel, and a human viewer connected through the session gateway."
      style={{ maxWidth: "100%", height: "auto", display: "block" }}
    >
      <defs>
        <marker
          id="arrow"
          viewBox="0 0 10 10"
          refX="9"
          refY="5"
          markerWidth="7"
          markerHeight="7"
          orient="auto-start-reverse"
        >
          <path d="M 0 0 L 10 5 L 0 10 z" fill="#555" />
        </marker>
      </defs>

      <style>{`
        .box { fill: #f5f7ff; stroke: #4f6df5; stroke-width: 1.5; rx: 8; }
        .boxdark { fill: #1e2440; stroke: #7d93f9; stroke-width: 1.5; }
        .data { fill: #f4faf6; stroke: #2e9e6b; stroke-width: 1.5; }
        .datadark { fill: #17251e; stroke: #3fbf87; stroke-width: 1.5; }
        .svc { font-size: 14px; font-weight: 600; }
        .sub { font-size: 11px; fill: #666; }
        .grp { font-size: 12px; font-weight: 700; letter-spacing: 1px; fill: #888; }
        .edge { stroke: #555; stroke-width: 1.5; fill: none; marker-end: url(#arrow); }
      `}</style>

      {/* group frames */}
      <text x="40" y="34" className="grp">CONTROL PLANE (YOUR HOST / CLUSTER)</text>
      <rect x="30" y="44" width="420" height="400" className="box" fillOpacity="0.25" />
      <text x="600" y="34" className="grp">WORKER VM (YOUR CLOUD ACCOUNT, ONE PER SESSION)</text>
      <rect x="590" y="44" width="330" height="180" className="box" fillOpacity="0.25" />
      <text x="600" y="284" className="grp">VIEWER</text>
      <rect x="590" y="294" width="330" height="150" className="box" fillOpacity="0.25" />

      {/* control-plane services */}
      <rect x="60" y="70" width="170" height="54" className="box" />
      <text x="145" y="93" textAnchor="middle" className="svc">solti-api</text>
      <text x="145" y="110" textAnchor="middle" className="sub">REST · auth · bootstrap · :8080</text>

      <rect x="250" y="70" width="170" height="54" className="box" />
      <text x="335" y="93" textAnchor="middle" className="svc">solti-scheduler</text>
      <text x="335" y="110" textAnchor="middle" className="sub">dispatch · cron · idle-kill</text>

      <rect x="60" y="150" width="170" height="54" className="box" />
      <text x="145" y="173" textAnchor="middle" className="svc">solti-session-gateway</text>
      <text x="145" y="190" textAnchor="middle" className="sub">tunnel + viewer relay · :8090</text>

      <rect x="250" y="150" width="170" height="54" className="box" />
      <text x="335" y="173" textAnchor="middle" className="svc">solti-dashboard</text>
      <text x="335" y="190" textAnchor="middle" className="sub">operator SPA (nginx)</text>

      {/* data services */}
      <rect x="60" y="250" width="170" height="46" className="data" />
      <text x="145" y="271" textAnchor="middle" className="svc">Postgres 18</text>
      <text x="145" y="287" textAnchor="middle" className="sub">all durable state</text>

      <rect x="250" y="250" width="170" height="46" className="data" />
      <text x="335" y="271" textAnchor="middle" className="svc">Redis</text>
      <text x="335" y="287" textAnchor="middle" className="sub">locks · cooldowns · pub/sub</text>

      <rect x="60" y="330" width="170" height="46" className="data" />
      <text x="145" y="351" textAnchor="middle" className="svc">Object store</text>
      <text x="145" y="367" textAnchor="middle" className="sub">RustFS/MinIO (builtin)</text>

      <rect x="250" y="330" width="170" height="46" className="data" />
      <text x="335" y="351" textAnchor="middle" className="svc">registry:2</text>
      <text x="335" y="367" textAnchor="middle" className="sub">builtin OCI registry</text>

      {/* worker VM */}
      <rect x="620" y="70" width="270" height="54" className="box" />
      <text x="755" y="93" textAnchor="middle" className="svc">session container</text>
      <text x="755" y="110" textAnchor="middle" className="sub">agent runtime · template image</text>

      <rect x="620" y="150" width="270" height="54" className="box" />
      <text x="755" y="173" textAnchor="middle" className="svc">soltivm-init</text>
      <text x="755" y="190" textAnchor="middle" className="sub">one-time bootstrap → tunnel join</text>

      {/* viewer */}
      <rect x="620" y="320" width="270" height="54" className="box" />
      <text x="755" y="343" textAnchor="middle" className="svc">human viewer</text>
      <text x="755" y="360" textAnchor="middle" className="sub">dashboard / live session view</text>

      {/* edges */}
      {/* scheduler provisions VM via cloud API with host-attached IAM */}
      <path d="M 420 97 C 500 97, 520 60, 588 60" className="edge" />
      <text x="470" y="52" textAnchor="middle" className="sub">provision (spot VM, host-attached IAM)</text>

      {/* VM → API one-time bootstrap pull */}
      <path d="M 620 200 C 560 200, 520 230, 480 230 C 420 230, 380 150, 360 128" className="edge" />
      <text x="490" y="222" textAnchor="middle" className="sub">POST /internal/vm/bootstrap</text>
      <text x="490" y="236" textAnchor="middle" className="sub">(one-time SOLTI_VM_TOKEN)</text>

      {/* VM outbound tunnel to gateway */}
      <path d="M 620 176 C 540 176, 300 130, 232 158" className="edge" />
      <text x="420" y="150" textAnchor="middle" className="sub">outbound-only WSS /tunnel</text>

      {/* viewer to gateway */}
      <path d="M 620 347 C 500 347, 380 300, 232 196" className="edge" />
      <text x="430" y="330" textAnchor="middle" className="sub">WSS /view (viewer relay)</text>

      {/* api to data stores */}
      <path d="M 145 124 L 145 250" className="edge" />
      <path d="M 335 124 L 335 250" className="edge" />
      <path d="M 110 204 C 110 240, 130 300, 140 330" className="edge" />
      <path d="M 300 204 L 320 330" className="edge" />
    </svg>
  );
}
