// SessionsPage component tests (the §7.1 dashboard views): the session
// list with live state and the "New session" create form — against a
// mocked fetch implementing the §7.1 REST shapes.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, cleanup, waitFor, fireEvent } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { SessionsPage } from "./SessionsPage";
import type { AgentSession } from "../api";

beforeEach(() => {
	localStorage.setItem("solti.access_token", "test-token");
});

afterEach(() => {
	cleanup();
	vi.restoreAllMocks();
	localStorage.clear();
});

const session: AgentSession = {
	id: "sess-1",
	project_id: "proj-1",
	state: "running",
	template: { prompt: "clean up the bucket", image: "ghcr.io/solti-oss/agent-image:latest" },
	started_at: "2026-12-22T02:00:00Z",
	created_at: "2026-12-22T01:59:00Z",
};

function jsonResponse(body: unknown, status = 200): Response {
	return new Response(JSON.stringify(body), { status });
}

function renderSessionsPage() {
	return render(
		<MemoryRouter initialEntries={["/org/org-1/project/proj-1/sessions"]}>
			<Routes>
				<Route path="/org/:orgId/project/:projectId/sessions" element={<SessionsPage />} />
			</Routes>
		</MemoryRouter>,
	);
}

describe("SessionsPage", () => {
	it("lists agent sessions with their live state", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.endsWith("/agent-sessions")) {
				const headers = new Headers(init?.headers);
				expect(headers.get("Authorization")).toBe("Bearer test-token");
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderSessionsPage();
		await waitFor(() => expect(screen.getByText("sess-1")).toBeTruthy());
		expect(screen.getByText("running")).toBeTruthy();
		expect(screen.getByText("clean up the bucket")).toBeTruthy();
	});

	it("shows the empty state before any session exists", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
			if (String(input).endsWith("/agent-sessions")) {
				return Promise.resolve(jsonResponse([]));
			}
			return Promise.reject(new Error(`unexpected fetch ${String(input)}`));
		});
		renderSessionsPage();
		await waitFor(() => expect(screen.getByText(/No agent sessions yet/)).toBeTruthy());
	});

	it("create form POSTs the template with parsed entrypoint/args and optional numbers", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.endsWith("/agent-sessions") && init?.method === "POST") {
				return Promise.resolve(jsonResponse({ ...session, id: "sess-new", state: "scheduled", template: undefined }, 201));
			}
			if (url.endsWith("/agent-sessions")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderSessionsPage();
		fireEvent.click(screen.getByText("New session"));
		fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "refactor the parser" } });
		fireEvent.change(screen.getByLabelText("Image"), { target: { value: "example/agent:2" } });
		// Comma-separated and JSON-array forms both parse to string arrays.
		fireEvent.change(screen.getByLabelText("Entrypoint"), { target: { value: "claude, --verbose" } });
		fireEvent.change(screen.getByLabelText("Args"), { target: { value: '["--dangerously-skip-permissions"]' } });
		fireEvent.change(screen.getByLabelText("Per-run budget USD"), { target: { value: "0.5" } });
		fireEvent.change(screen.getByLabelText("Timeout seconds"), { target: { value: "1200" } });
		fireEvent.click(screen.getByText("Create session"));

		await waitFor(() => {
			expect(fetchMock.mock.calls.some(([, i]) => i?.method === "POST")).toBe(true);
		});
		const post = fetchMock.mock.calls.find(([, i]) => i?.method === "POST")!;
		expect(String(post[0])).toBe("/v1/orgs/org-1/projects/proj-1/agent-sessions");
		const headers = new Headers((post[1] as RequestInit).headers);
		expect(headers.get("Authorization")).toBe("Bearer test-token");
		expect(headers.get("Content-Type")).toBe("application/json");
		const body = JSON.parse(String((post[1] as RequestInit).body));
		expect(body.prompt).toBe("refactor the parser");
		expect(body.image).toBe("example/agent:2");
		expect(body.entrypoint).toEqual(["claude", "--verbose"]);
		expect(body.args).toEqual(["--dangerously-skip-permissions"]);
		expect(body.budget_usd).toBe(0.5);
		expect(body.timeout_seconds).toBe(1200);

		// Success surfaces the created session and refreshes the list.
		await waitFor(() => expect(screen.getByText(/Session sess-new created \(scheduled\)/)).toBeTruthy());
		await waitFor(() => expect(screen.getByText("sess-1")).toBeTruthy());
	});

	it("omits unset optional fields from the POST body", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.endsWith("/agent-sessions") && init?.method === "POST") {
				return Promise.resolve(jsonResponse({ ...session, id: "sess-min" }, 201));
			}
			if (url.endsWith("/agent-sessions")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderSessionsPage();
		fireEvent.click(screen.getByText("New session"));
		fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "just the prompt" } });
		fireEvent.click(screen.getByText("Create session"));
		await waitFor(() => {
			expect(fetchMock.mock.calls.some(([, i]) => i?.method === "POST")).toBe(true);
		});
		const post = fetchMock.mock.calls.find(([, i]) => i?.method === "POST")![1] as RequestInit;
		const body = JSON.parse(String(post.body));
		expect(body.prompt).toBe("just the prompt");
		expect("image" in body).toBe(false);
		expect("entrypoint" in body).toBe(false);
		expect("args" in body).toBe(false);
		expect("budget_usd" in body).toBe(false);
		expect("timeout_seconds" in body).toBe(false);
	});

	it("surfaces client-side validation errors without a POST", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
			if (String(input).endsWith("/agent-sessions")) {
				return Promise.resolve(jsonResponse([]));
			}
			return Promise.reject(new Error(`unexpected fetch ${String(input)}`));
		});
		renderSessionsPage();
		fireEvent.click(screen.getByText("New session"));
		// Missing prompt.
		fireEvent.click(screen.getByText("Create session"));
		expect(await screen.findByText("prompt is required")).toBeTruthy();
		// Bad list syntax.
		fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "p" } });
		fireEvent.change(screen.getByLabelText("Entrypoint"), { target: { value: "[not json" } });
		fireEvent.click(screen.getByText("Create session"));
		expect(await screen.findByText(/entrypoint\/args must be a JSON array of strings/)).toBeTruthy();
		// Negative budget.
		fireEvent.change(screen.getByLabelText("Entrypoint"), { target: { value: "" } });
		fireEvent.change(screen.getByLabelText("Per-run budget USD"), { target: { value: "-1" } });
		fireEvent.click(screen.getByText("Create session"));
		expect(await screen.findByText("budget_usd must be a non-negative number")).toBeTruthy();
		expect(fetchMock.mock.calls.some(([, i]) => i?.method === "POST")).toBe(false);
	});

	it("surfaces API errors from the create endpoint", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.endsWith("/agent-sessions") && init?.method === "POST") {
				return Promise.resolve(jsonResponse({ error: "secret sealing unavailable" }, 503));
			}
			if (url.endsWith("/agent-sessions")) {
				return Promise.resolve(jsonResponse([]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderSessionsPage();
		fireEvent.click(screen.getByText("New session"));
		fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "p" } });
		fireEvent.click(screen.getByText("Create session"));
		await waitFor(() => expect(screen.getByText(/secret sealing unavailable/)).toBeTruthy());
	});
});
