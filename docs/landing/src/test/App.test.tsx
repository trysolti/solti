import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import App from "../App";

describe("docs landing App", () => {
  it("renders the owner-confirmed hero, feature grid and real external links", () => {
    render(<App />);

    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Agents that run while you sleep");
    expect(screen.getByText("Scheduled sessions in your cloud, finished before your morning coffee.")).toBeInTheDocument();
    expect(screen.getAllByRole("heading", { level: 3 })).toHaveLength(10); // 6 features + 4 steps
    // header, hero and footer all link out — verify every instance is real
    for (const link of screen.getAllByRole("link", { name: "GitHub" })) {
      expect(link).toHaveAttribute("href", "https://github.com/solti-oss/solti");
    }
    for (const link of screen.getAllByRole("link", { name: "API Reference" })) {
      expect(link).toHaveAttribute("href", "https://api.docs.solti.run");
    }
    for (const link of screen.getAllByRole("link", { name: "Scarcity" })) {
      expect(link).toHaveAttribute("href", "https://scarcity.solti.run");
    }
    // the quickstart CTA must keep pointing at the docs quickstart page
    expect(screen.getByRole("link", { name: /quickstart/i })).toHaveAttribute(
      "href",
      "https://docs.solti.run/getting-started/quickstart/",
    );
    expect(screen.getByText("docker compose up -d --build")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /switch to dark mode/i })).toBeInTheDocument();
  });

  it("flips data-theme on the root and persists the override (solti theme contract)", async () => {
    localStorage.removeItem("solti.theme");
    const user = userEvent.setup();
    render(<App />);

    const btn = screen.getByRole("button", { name: /switch to dark mode/i });
    await user.click(btn);
    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(localStorage.getItem("solti.theme")).toBe("dark");

    await user.click(screen.getByRole("button", { name: /switch to light mode/i }));
    expect(document.documentElement.dataset.theme).toBe("light");
    localStorage.removeItem("solti.theme");
  });
});
