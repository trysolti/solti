import { themes as prismThemes } from "prism-react-renderer";
import type { Config } from "@docusaurus/types";
import type * as Preset from "@docusaurus/preset-classic";

const config: Config = {
  title: "Solti",
  tagline: "Self-hostable scheduler for AI agent sessions",
  favicon: "img/favicon.svg",

  url: "https://docs.solti.run",
  baseUrl: "/",
  organizationName: "solti-oss",
  projectName: "solti",

  onBrokenLinks: "throw",

  markdown: {
    hooks: {
      onBrokenMarkdownLinks: "throw",
    },
  },

  i18n: {
    defaultLocale: "en",
    locales: ["en"],
  },

  presets: [
    [
      "classic",
      {
        docs: {
          // The whole host is the docs site: pages live at the root
          // (e.g. /introduction/platform-overview).
          routeBasePath: "/",
          sidebarPath: "./sidebars.ts",
        },
        blog: false,
        theme: {
          customCss: "./src/css/custom.css",
        },
      } satisfies Preset.Options,
    ],
  ],

  themes: [
    [
      "@easyops-cn/docusaurus-search-local",
      {
        hashed: true,
        // Docs are mounted at the site root (docs.routeBasePath: "/"),
        // so the search index must cover the whole route tree.
        docsRouteBasePath: ["/"],
      },
    ],
  ],

  themeConfig: {
    colorMode: {
      defaultMode: "light",
      disableSwitch: false,
      respectPrefersColorScheme: true,
    },
    navbar: {
      title: "Solti",
      logo: {
        alt: "Solti",
        src: "img/solti-mark.svg",
      },
      items: [
        {
          type: "docSidebar",
          sidebarId: "docs",
          position: "left",
          label: "Docs",
        },
        {
          href: "https://api.docs.solti.run",
          label: "API Reference",
          position: "left",
        },
        {
          href: "https://solti.run",
          label: "Landing",
          position: "right",
        },
        {
          href: "https://github.com/solti-oss/solti",
          label: "GitHub",
          position: "right",
        },
        {
          type: "search",
          position: "right",
        },
      ],
    },
    footer: {
      style: "dark",
      links: [
        {
          title: "Docs",
          items: [
            { label: "Platform Overview", to: "/introduction/platform-overview" },
            { label: "Quickstart", to: "/getting-started/quickstart" },
            { label: "Configuration", to: "/configuration/config-file" },
          ],
        },
        {
          title: "Project",
          items: [
            { label: "GitHub", href: "https://github.com/solti-oss/solti" },
            { label: "Landing", href: "https://solti.run" },
            {
              label: "API Reference",
              href: "https://api.docs.solti.run",
            },
          ],
        },
      ],
      copyright: `Copyright © ${new Date().getFullYear()} Solti. AGPL-3.0 (core) · Apache-2.0 (SDKs) · CC-BY-4.0 (docs).`,
    },
    prism: {
      theme: prismThemes.github,
      darkTheme: prismThemes.dracula,
      additionalLanguages: ["go", "yaml", "hcl"],
    },
  },
};

export default config;
