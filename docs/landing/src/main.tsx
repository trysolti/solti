import React from "react";
import { createRoot } from "react-dom/client";
// Self-hosted fonts (no font CDNs): Inter for UI, JetBrains Mono for
// commands/IDs, Source Serif 4 for the upright editorial hero display.
import "@fontsource-variable/inter";
import "@fontsource-variable/jetbrains-mono";
import "@fontsource-variable/source-serif-4";
import App from "./App";
import "./styles/tokens.css";
import "./styles/base.css";
import "./styles/components.css";
import "./styles/landing.css";

createRoot(document.getElementById("root")!).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>,
);
