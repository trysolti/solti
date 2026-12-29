// Brand + public-voice revision lane: five independent children.
const BRAND = `BRAND REFERENCE (use as reference, NOT a pixel-clone):
- Solti identity = warm orange ramp. Logo gradient #F7B23C -> #FF550E. Light theme: primary #c2410c (WCAG-safe on white), hover/darker steps #b03a0b, #a6370a, light steps #d9541c/#ef6c2e/#fb923c. Dark theme: primary #f7b23c on background #0b0d12, surface #12151d, body text #d5d9e2.
- Official mark: /Volumes/Work/projects/solti-company/landing/public/logos/solti-mark.svg (169x236 orange-gradient geometric crescent-S; copy it into your app, derive favicon from it).
- Fonts: Inter (UI sans), JetBrains Mono (mono for commands/IDs/code), Source Serif 4 (optional, upright serif editorial accent ONLY - never italic display). Self-host via @fontsource-variable/* pnpm packages; no font CDNs.
- Light default + dark toggle (persisted, prefers-color-scheme), as v3 did.
- v3 references you may read (do not clone verbatim): /Volumes/Work/projects/solti/v3/solti-landing/src/style.css (token structure), /Volumes/Work/projects/solti/v3/solti-docs/src/css/custom.css (docs theme).

ANTI-SLOP RULES (from impeccable.style's 63-check list; hard requirements - we are an AI agent building this UI, so hold this bar):
- NO purple gradients, glassmorphism, neon glow, ambient radial halos/spotlights, gradient text, cyberpunk dark-with-glow. NO decorative grid backgrounds, hard offset shadows, thick colored side-stripe borders, hairline-border+wide-shadow combos, blob radii.
- Typography: no badge/pill above the hero headline; no rounded icon tiles stacked above headings; no italic serif display headline; no oversized hero headline; body letter-spacing 0; clear size hierarchy between heading/body (not near-identical); pair sans + mono at minimum (single-family-everything is slop).
- Copy: no "world-class/enterprise-grade/next-generation/supercharge/seamless"; no forced-contrast taglines ("Not a feature. A platform."); no em-dash chains; no repeated identical strings.
- Layout: no tiny numbered section labels (01/02/03); vary section spacing rhythm (not monotonous equal blocks); no nested cards; no clipped menus.
- Quality: WCAG AA contrast everywhere; sequential heading levels h1->h2->h3; body line-height >= 1.5; body text >= 14px (11-12px only for uppercase micro-labels); no JS console errors; every link/button actually works.`;

const PUBLIC = `PUBLIC-VOICE CONTENT RULES (the product must read as if it has ALWAYS been this):
- No version history: never mention v3, v4, "the pivot", "previous versions", migration, "what was removed". If a page exists about migrating from v3, DELETE the page and every link to it.
- No internal artifacts: spec-section citations (§N), decision codes (B-1/B-3...), workstream/gate codes (W-numbers, G-*), mentions of constitution/changes/spec files, internal project IDs (solti-prod, solti-487108, hghwang-company), Firebase/infra internals, absolute local paths, "owner"/"founder decision" language, internal dates (2026-12-XX).
- Facts only, stated as product truths: self-hosted; your own cloud account; estimation-only cost visibility; no vendor lock-in. Never frame anything as "removed"/"stripped" - those concepts simply do not appear.
- All content in ENGLISH.`;

const [
  landing,
  docs,
  api,
  scarcity,
  company,
] = await runs.all([
  {
    key: "landing-rework",
    label: "Rebrand solti.run landing",
    agent: "worker",
    cwd: "/Volumes/Work/projects/solti",
    task: `Rework the existing marketing landing SPA at /Volumes/Work/projects/solti/v4/solti/docs/landing/ (it exists; keep its React 18 + Vite + TS structure, tests, firebase.json/.firebaserc untouched) to the Solti brand. It currently uses a purple #5B5BD6 accent ported from another product - that is wrong.

WRITE BOUNDARY: only modify files under /Volumes/Work/projects/solti/v4/solti/docs/landing/. Do not deploy, do not git commit.

${BRAND}

WORK ITEMS:
1. Replace the purple token system with the Solti orange ramp tokens above (light + dark). Review src/styles/*.css and port the needed structure (you may restructure the CSS if it serves the design).
2. Copy the official mark to public/ (e.g. public/solti-mark.svg) and use it in the header wordmark area and as favicon (a square-safe rendition is fine; the mark itself is fine as favicon.svg). Update index.html favicon link.
3. Add self-hosted fonts: @fontsource-variable/inter, @fontsource-variable/jetbrains-mono, and @fontsource-variable/source-serif-4 (optional if used). Import in main.tsx.
4. Restyle per anti-slop rules: flat surfaces, hairline borders, restrained shadows, mono for the terminal card, distinct type scale. Keep the existing page structure (hero + terminal quickstart + features + how-it-works + footer) but polish copy: no generic claims, honest and concrete (facts: spot VMs in your own cloud account; single cloud per deployment; host-attached IAM, zero stored cloud keys; cron agent sessions; live viewer; built-in storage + OCI registry in one compose stack; per-session estimated cloud cost; Apache-2.0/MIT).
5. Keep the Quickstart CTA pointing to https://docs.solti.run/getting-started/quickstart/ and the hero terminal commands exactly as they are (they are real and verified).
6. Update the vitest test if it asserts anything about colors/structure that changed (external-link audit must still pass: all links real).

VALIDATION (must actually run): cd /Volumes/Work/projects/solti/v4/solti/docs/landing && pnpm install && pnpm build (exit 0) && pnpm test (all pass).

EXPECTED OUTPUT: summary of the rebrand (tokens, fonts, mark usage), copy changes, build+test results, deviations. Under 30 lines.`,
  },
  {
    key: "docs-rework",
    label: "Rebrand + de-internalize docs site",
    agent: "worker",
    cwd: "/Volumes/Work/projects/solti",
    task: `Rework the Docusaurus docs site at /Volumes/Work/projects/solti/v4/solti/docs/site/ (exists; keep structure, search, routing) in two dimensions: (A) rebrand to Solti orange; (B) de-internalize ALL content to public voice.

WRITE BOUNDARY: only modify files under /Volumes/Work/projects/solti/v4/solti/docs/site/. Do not deploy, do not git commit.

${BRAND}

${PUBLIC}

WORK ITEMS:
A. Rebrand: write src/css/custom.css with the orange token ramp above (read /Volumes/Work/projects/solti/v3/solti-docs/src/css/custom.css as the direct reference for the Docusaurus/Infima variable mapping and dark theme, but do not clone blindly). Static favicon from the official mark (copy into static/, point docusaurus.config.ts favicon at it; a simple square-safe svg is fine). Navbar/footer accent styling consistent with the ramp. No purple anywhere.
B. De-internalize:
   1. DELETE introduction/migrating-from-v3 (page + _category_ entries + every link/reference to it).
   2. Grep the whole docs/ content for: "v3", "v4", "migrat", "(§", "B-1", "B-2", "B-3", "W1", "W10", "G-", "solti-prod", "487108", "constitution", "spec.md", "owner", "/Volumes/", "workstream", "change 00", "2026-12". Fix every hit per the public-voice rules: rewrite as a plain product fact or delete. (e.g. "per decision B-3, single cloud" -> "Solti targets exactly one cloud per deployment"; "(§9.2)" -> delete the citation.) Some hits are false positives (e.g. "W1" inside words) - judge each.
   3. Check docusaurus.config.ts (tagline, footer, themeConfig) for internal references; keep url https://docs.solti.run, navbar links (Docs, API Reference https://api.docs.solti.run, Landing https://solti.run, GitHub https://github.com/solti-oss/solti).
   4. Keep all technical content accurate: every command/config key/endpoint must remain grounded in the v4 code (api/internal/server/server.go, internal/config, cli/, deploy/, sdks/) - do not invent features while rewriting.
   5. All pages keep frontmatter; English only.

VALIDATION (must actually run): cd /Volumes/Work/projects/solti/v4/solti/docs/site && pnpm install && pnpm build - must exit 0 with onBrokenLinks: 'throw' (deleting the migrating page must leave zero broken links).

EXPECTED OUTPUT: rebrand summary, list of de-internalization edits (file: what changed, categorized), deleted pages, remaining grep hits with justification, build result. Under 50 lines.`,
  },
  {
    key: "api-rebrand",
    label: "Rebrand + scrub API reference",
    agent: "worker",
    cwd: "/Volumes/Work/projects/solti",
    task: `Rework the OpenAPI + Redocly API reference package at /Volumes/Work/projects/solti/v4/solti/docs/api-reference/ (exists; keep the 22-operation spec and schemas untouched in substance).

WRITE BOUNDARY: only modify files under /Volumes/Work/projects/solti/v4/solti/docs/api-reference/. Do not deploy, do not git commit.

${BRAND}

${PUBLIC}

WORK ITEMS:
1. Reocly theme: update the build script's theme flags in package.json to the Solti ramp - primary.main #d97706 (the WCAG-safer amber step of the brand ramp; NOT purple), typography fontFamily Inter, keep curl+python code samples and hideDownloadButton. Update redocly.yaml if it carries theme options.
2. Scrub openapi.yaml for internal references: no "v4"/"v3"/version-history framing in info.description or tag descriptions; set info.version to 1.0.0 (this is the product's public API, first release); the /internal/* exclusion note stays but phrased publicly ("worker-plane endpoints authenticated by one-time VM tokens are not part of the public API"); remove any (§N) citations. Do NOT change paths, operations, or schema field names.
3. Regenerate api-reference-build/ via pnpm build.

VALIDATION (must actually run): cd /Volumes/Work/projects/solti/v4/solti/docs/api-reference && pnpm install && pnpm lint (zero errors) && pnpm build (index.html rebuilt, non-trivial size).

EXPECTED OUTPUT: theme changes, scrubbed strings (before/after), lint/build results. Under 25 lines.`,
  },
  {
    key: "scarcity-rework",
    label: "Scarcity landing split + logo",
    agent: "worker",
    cwd: "/Volumes/Work/projects/solti",
    task: `Rework the Scarcity web SPA at /Volumes/Work/projects/solti/v4/scarcity/web/ (exists; React 18 + Vite + TS, vitest) in two items: (A) the landing page must be fully standalone - NO app sidebar; (B) integrate the new Scarcity logo mark.

WRITE BOUNDARY: only modify files under /Volumes/Work/projects/solti/v4/scarcity/web/. Do not deploy, do not git commit. Do NOT change the scarcity design system (tokens.css, colors, §12 look stays as-is - this is a structure + logo change, NOT a rebrand).

CONTEXT: src/App.tsx currently wraps ALL routes (including "/" = Landing) in <AppShell> (src/components/AppShell.tsx) which renders the left sidebar. The landing page (src/pages/Landing.tsx, has its own footer) must be separated from that shell.

WORK ITEMS:
1. App.tsx: render Landing (both "/" and the "*" fallback) OUTSIDE AppShell; /explorer, /alerts, /dashboard/*, /privacy keep the AppShell exactly as today.
2. Landing.tsx: add a proper standalone site header consistent with the existing design tokens: the new logo mark (public/scarcity-mark.svg - three capacity-ramp bars, already authored) + "Scarcity" wordmark + beta chip, nav links (Explorer, Alerts, Dashboard), Sign in link to /dashboard, and the existing ThemeToggle. Sticky, responsive (collapses sanely on mobile). Keep the existing footer.
3. AppShell.tsx sidebar: replace the text "S" brand-mark box with the new mark (img src /scarcity-mark.svg, ~24-28px) + wordmark, same layout otherwise.
4. Favicon: point index.html's icon at /scarcity-mark.svg (copy as favicon.svg if the current link expects a specific name).
5. Tests: update any tests that assert the old structure (Landing.test.tsx may snapshot the sidebar presence; App tests). All tests must pass; run the full suite.

VALIDATION (must actually run): cd /Volumes/Work/projects/solti/v4/scarcity/web && pnpm install && pnpm test (all pass) && pnpm build (exit 0).

EXPECTED OUTPUT: structure changes, logo integration points, test updates, build+test results. Under 30 lines.`,
  },
  {
    key: "company-landing",
    label: "Company landing: Topograff out, Scarcity in",
    agent: "worker",
    cwd: "/Volumes/Work/projects/solti",
    task: `Update the solti.company corporate landing at /Volumes/Work/projects/solti-company/landing/ (Astro 7): remove Topograff, add Scarcity, update the Solti description to the current product.

WRITE BOUNDARY: only modify files under /Volumes/Work/projects/solti-company/landing/. Do not deploy, do not git commit.

FACTS:
- Solti (solti.run): self-hostable scheduler for AI agent sessions. Define a session template (prompt, model, container image, env, timeout); Solti provisions a spot VM in your own cloud account (GCP/AWS/Azure), runs the session container, tunnels and streams it live, and tears it down. Cron scheduling for recurring sessions. Open source (Apache-2.0/MIT).
- Scarcity (scarcity.solti.run): spot & commitment intelligence for cloud compute. Compare spot prices, eviction stability, and commitment breakevens across AWS, GCP, and Azure.
- New Scarcity mark already authored at /Volumes/Work/projects/solti-company/landing/public/logos/scarcity-mark.svg (three capacity-ramp bars).

WORK ITEMS:
1. src/pages/index.astro: remove every Topograff mention - the ProductCard, the nav link, the hero sentence ("Currently shipping Solti and Topograff" -> "Currently shipping Solti and Scarcity" with link to https://scarcity.solti.run), all meta/og descriptions (4 spots referencing "Builders of Solti and Topograff" -> "...Solti and Scarcity"). Delete public/logos/topograff-mark.svg.
2. Replace the Topograff ProductCard with a Scarcity one: href https://scarcity.solti.run, logo /logos/scarcity-mark.svg (logoAlt "Scarcity logo", consider logoHeight ~30 since the mark is square), kicker "Cloud intelligence", title "Scarcity", description "Spot & commitment intelligence for cloud compute. Compare spot prices, eviction stability, and commitment breakevens across AWS, GCP, and Azure.", linkLabel "scarcity.solti.run".
3. Update the Solti ProductCard: kicker "Agent infrastructure", description "Self-hostable scheduler for AI agent sessions. Define a session template; Solti provisions a spot VM in your own cloud account, runs it, streams it live, and tears it down - with cron scheduling for recurring sessions.", linkLabel "solti.run".
4. Check og-src/og.html for Topograff text; if present, update the text. Regenerating public/og-image.png is optional: only attempt it if a straightforward tool path exists (photocraft-cli may render HTML to PNG; do not burn excessive time). If not regenerated, note it as pending.
5. Keep everything else (design, structure, deploy config) as-is.

VALIDATION (must actually run): cd /Volumes/Work/projects/solti-company/landing && pnpm install && pnpm build (exit 0). Also grep -ri topograff src/ public/ must return nothing.

EXPECTED OUTPUT: edit summary, grep proof (zero topograff hits), build result, og-image status. Under 25 lines.`,
  },
]);
return { landing: landing.output, docs: docs.output, api: api.output, scarcity: scarcity.output, company: company.output };
