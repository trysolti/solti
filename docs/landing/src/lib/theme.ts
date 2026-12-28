import { useCallback, useEffect, useState } from "react";

/* Theme contract mirrors @scarcity/web: `data-theme` on the document root,
   persisted manual override, prefers-color-scheme default. index.html's
   inline script applies the same key before first paint (no flash). */

export type Theme = "light" | "dark";

const STORAGE_KEY = "solti.theme";

function initialTheme(): Theme {
  const saved = localStorage.getItem(STORAGE_KEY);
  if (saved === "light" || saved === "dark") return saved;
  return window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

export function useTheme() {
  const [theme, setTheme] = useState<Theme>(initialTheme);

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
  }, [theme]);

  const toggle = useCallback(() => {
    setTheme((t) => {
      const next = t === "dark" ? "light" : "dark";
      localStorage.setItem(STORAGE_KEY, next);
      return next;
    });
  }, []);

  return { theme, toggle };
}
