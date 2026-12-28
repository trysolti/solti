import { useTheme } from "../lib/theme";

/* Light/dark toggle — same behavior as @scarcity/web: flips data-theme on
   the root and persists the override. */
export function ThemeToggle() {
  const { theme, toggle } = useTheme();
  return (
    <button
      type="button"
      className="icon-btn"
      onClick={toggle}
      aria-label={theme === "dark" ? "Switch to light mode" : "Switch to dark mode"}
      title="Toggle theme"
    >
      {theme === "dark" ? "☀" : "🌙"}
    </button>
  );
}
