// CronPage component tests (the §9 dashboard views): definitions list
// with actions, runs section, transcript link, and the create form —
// against a mocked fetch implementing the §9.3 REST shapes.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, cleanup, waitFor, fireEvent } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { CronPage } from "./CronPage";
import type { CronRun, CronSession } from "./api";

beforeEach(() => {
	// Each test re-seeds the token: afterEach clears the localStorage.
	localStorage.setItem("solti.access_token", "test-token");
});

afterEach(() => {
	cleanup();
	vi.restoreAllMocks();
	localStorage.clear();
});

const session: CronSession = {
	id: "cron-1",
	project_id: "proj-1",
	name: "nightly",
	schedule_cron: "0 2 * * *",
	schedule_tz: "UTC",
	concurrency_policy: "forbid",
	workspace_mode: "ephemeral",
	enabled: true,
	next_run_at: "2026-12-23T02:00:00Z",
	skipped_count: 2,
	created_at: "2026-12-22T00:00:00Z",
};

const run: CronRun = {
	id: "run-1",
	cron_session_id: "cron-1",
	agent_session_id: "sess-1",
	trigger: "scheduled",
	state: "completed",
	agent_session_state: "completed",
	started_at: "2026-12-22T02:00:00Z",
	finished_at: "2026-12-22T02:01:30Z",
	created_at: "2026-12-22T02:00:00Z",
};

const disabled: CronSession = {
	...session,
	id: "cron-2",
	name: "flaky",
	enabled: false,
	disabled_reason: "consecutive_failures",
	disable_after_failures: 3,
	failure_streak: 3,
	monthly_budget_usd: 25,
};

function jsonResponse(body: unknown, status = 200): Response {
	return new Response(JSON.stringify(body), { status });
}

function renderCronPage() {
	return render(
		<MemoryRouter initialEntries={["/org/org-1/project/proj-1/crons"]}>
			<Routes>
				<Route path="/org/:orgId/project/:projectId/crons" element={<CronPage />} />
			</Routes>
		</MemoryRouter>,
	);
}

describe("CronPage", () => {
	it("renders definitions with schedule, enabled flag and next run", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		await waitFor(() => expect(screen.getByText("nightly")).toBeTruthy());
		expect(screen.getByText("0 2 * * *")).toBeTruthy();
		expect(screen.getAllByText("yes").length).toBeGreaterThan(0);
	});

	it("loads runs of the selected definition with a transcript link", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions/cron-1/runs")) {
				const headers = new Headers(init?.headers);
				expect(headers.get("Authorization")).toBe("Bearer test-token");
				return Promise.resolve(jsonResponse([run]));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		await waitFor(() => expect(screen.getByText("nightly")).toBeTruthy());
		fireEvent.click(screen.getByText("nightly"));
		await waitFor(() => expect(screen.getByText("run-1")).toBeTruthy());
		// "completed" appears twice (run state + live session state) —
		// assert on the plural count.
		expect(screen.getAllByText("completed").length).toBe(2);
		const link = screen.getByText("chat.jsonl") as HTMLAnchorElement;
		expect(link.getAttribute("href")).toBe(
			"/v1/orgs/org-1/projects/proj-1/cron-agent-sessions/cron-1/runs/run-1/transcript",
		);
		expect(link.getAttribute("target")).toBe("_blank");
	});

	it("pause PATCHes enabled=false", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions/cron-1") && init?.method === "PATCH") {
				return Promise.resolve(jsonResponse({ ...session, enabled: false }));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		await waitFor(() => expect(screen.getByText("Pause")).toBeTruthy());
		fireEvent.click(screen.getByText("Pause"));
		await waitFor(() => {
			const patch = fetchMock.mock.calls.find(
				([url, init]) => String(url).includes("/cron-agent-sessions/cron-1") && init?.method === "PATCH",
			);
			expect(patch).toBeTruthy();
		});
		const req = fetchMock.mock.calls.find(([, init]) => init?.method === "PATCH")![1] as RequestInit;
		expect(req).toBeTruthy();
		expect(JSON.parse(String(req.body))).toEqual({ enabled: false });
	});

	it("trigger POSTs to the trigger endpoint", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.includes("/trigger") && init?.method === "POST") {
				return Promise.resolve(jsonResponse(run));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		await waitFor(() => expect(screen.getByText("Trigger")).toBeTruthy());
		fireEvent.click(screen.getByText("Trigger"));
		await waitFor(() => {
			expect(
				fetchMock.mock.calls.some(
					([i, init]) =>
						String(i).endsWith("/cron-agent-sessions/cron-1/trigger") && init?.method === "POST",
				),
			).toBe(true);
		});
	});

	it("create form POSTs the §9.3 body and surfaces the one-time webhook secret", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions") && init?.method === "POST") {
				return Promise.resolve(jsonResponse({ ...session, webhook_secret: "whsec-abc" }));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		fireEvent.click(screen.getByText("New cron session"));
		fireEvent.change(screen.getByPlaceholderText("nightly-cleanup"), { target: { value: "nightly" } });
		fireEvent.change(screen.getByPlaceholderText("*/5 * * * *"), { target: { value: "0 2 * * *" } });
		fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "do the thing" } });
		fireEvent.click(screen.getByText("Create"));
		await waitFor(() => {
			expect(screen.getByText(/webhook secret \(shown once\)/)).toBeTruthy();
		});
		const post = fetchMock.mock.calls.find(([, init]) => init?.method === "POST")![1] as RequestInit;
		const body = JSON.parse(String(post.body));
		expect(body.name).toBe("nightly");
		expect(body.schedule_cron).toBe("0 2 * * *");
		expect(body.template.prompt).toBe("do the thing");
	});

	it("create form posts the §9.4 guardrail fields", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions") && init?.method === "POST") {
				return Promise.resolve(jsonResponse({ ...session }));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		fireEvent.click(screen.getByText("New cron session"));
		fireEvent.change(screen.getByPlaceholderText("nightly-cleanup"), { target: { value: "guarded" } });
		fireEvent.change(screen.getByPlaceholderText("*/5 * * * *"), { target: { value: "0 2 * * *" } });
		fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "p" } });
		fireEvent.change(screen.getByLabelText("Per-run budget USD"), { target: { value: "0.5" } });
		fireEvent.change(screen.getByLabelText("Monthly budget USD"), { target: { value: "25" } });
		fireEvent.change(screen.getByLabelText("Disable after N failures"), { target: { value: "3" } });
		fireEvent.change(screen.getByPlaceholderText("optional http(s) gate"), { target: { value: "https://ops.example.test/ready" } });
		fireEvent.click(screen.getByText("Create"));
		await waitFor(() => {
			expect(fetchMock.mock.calls.some(([, init]) => init?.method === "POST")).toBe(true);
		});
		const post = fetchMock.mock.calls.find(([, init]) => init?.method === "POST")![1] as RequestInit;
		const body = JSON.parse(String(post.body));
		expect(body.monthly_budget_usd).toBe(25);
		expect(body.disable_after_failures).toBe(3);
		expect(body.precheck_url).toBe("https://ops.example.test/ready");
		expect(body.template.budget_usd).toBe(0.5);
	});

	it("create form posts the notify policy and runs show the §9.5 summary", async () => {
		const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions/cron-1/runs")) {
				return Promise.resolve(jsonResponse([
					{
						...run,
						id: "run-done",
						state: "completed",
						summary: {
							last_assistant_message: "all 42 objects cleaned",
							exit_state: "completed",
							duration_s: 91,
							cost: { vm_usd: 0.036, tokens_usd: 0.011, total_usd: 0.047, tokens_provenance: "measured" },
						},
					},
				]));
			}
			if (url.includes("/cron-agent-sessions") && init?.method === "POST") {
				return Promise.resolve(jsonResponse({ ...session }));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		fireEvent.click(screen.getByText("New cron session"));
		fireEvent.change(screen.getByPlaceholderText("nightly-cleanup"), { target: { value: "digested" } });
		fireEvent.change(screen.getByPlaceholderText("*/5 * * * *"), { target: { value: "0 2 * * *" } });
		fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "p" } });
		fireEvent.change(screen.getByLabelText("Notify"), { target: { value: "always" } });
		fireEvent.click(screen.getByText("Create"));
		await waitFor(() => {
			expect(fetchMock.mock.calls.some(([, init]) => init?.method === "POST")).toBe(true);
		});
		const post = fetchMock.mock.calls.find(([, init]) => init?.method === "POST")![1] as RequestInit;
		expect(JSON.parse(String(post.body)).notify).toBe("always");

		// The run row shows the digest snippet + estimated cost.
		fireEvent.click(screen.getByText("nightly"));
		await waitFor(() => expect(screen.getByText("run-done")).toBeTruthy());
		expect(screen.getByText(/all 42 objects cleaned · \$0\.0470/)).toBeTruthy();
	});

	it("shows the disabled banner and run skip/exit reasons", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions/cron-2/runs")) {
				return Promise.resolve(jsonResponse([{ ...run, id: "run-skipped", state: "skipped", skip_reason: "precheck" }]));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session, disabled]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		await waitFor(() => expect(screen.getByText(/Auto-disabled by the budget guardrails/)).toBeTruthy());
		expect(screen.getByText(/flaky: consecutive_failures/)).toBeTruthy();
		fireEvent.click(screen.getByText("flaky"));
		await waitFor(() => expect(screen.getByText("run-skipped")).toBeTruthy());
		expect(screen.getByText("precheck")).toBeTruthy();
	});

	it("shows API errors in the error pane", async () => {
		vi.spyOn(globalThis, "fetch").mockResolvedValue(
			new Response(JSON.stringify({ error: "authentication required" }), { status: 401 }),
		);
		renderCronPage();
		await waitFor(() => expect(screen.getByText(/failed \(401\)/)).toBeTruthy());
	});

	it("empty project shows the empty state", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
			const url = String(input);
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		renderCronPage();
		await waitFor(() => expect(screen.getByText(/No cron sessions yet/)).toBeTruthy());
	});

	it("shows month-to-date spend next to the cap (§9.3 spend endpoint)", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
			const url = String(input);
			if (url.endsWith("/cron-agent-sessions/cron-1/spend")) {
				return Promise.resolve(jsonResponse({
					month_start: "2026-12-01T00:00:00Z",
					budget_usd: null,
					month_to_date_usd: { vm_usd: 0.036, tokens_usd: 0.011, total_usd: 0.047 },
					runs_count: 2,
					skipped_count: 1,
				}));
			}
			if (url.endsWith("/cron-agent-sessions/cron-2/spend")) {
				return Promise.resolve(jsonResponse({
					month_start: "2026-12-01T00:00:00Z",
					budget_usd: 25,
					month_to_date_usd: { vm_usd: 1, tokens_usd: 0.2, total_usd: 1.2 },
					runs_count: 5,
					skipped_count: 0,
				}));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session, disabled]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		const { container } = renderCronPage();
		await waitFor(() => expect(screen.getByText("$0.05")).toBeTruthy());
		expect(screen.getByText("$1.20")).toBeTruthy();
		expect(screen.getByText("$25/mo")).toBeTruthy();
		expect(container.querySelectorAll("td.cron-spend").length).toBe(2);
	});

	it("renders the spend column as N/A when the spend endpoint fails", async () => {
		vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
			const url = String(input);
			if (url.includes("/spend")) {
				return Promise.reject(new Error("spend unavailable"));
			}
			if (url.includes("/cron-agent-sessions") && !url.includes("/runs") && !url.includes("/spend")) {
				return Promise.resolve(jsonResponse([session]));
			}
			return Promise.reject(new Error(`unexpected fetch ${url}`));
		});
		const { container } = renderCronPage();
		await waitFor(() => expect(screen.getByText("nightly")).toBeTruthy());
		const cells = container.querySelectorAll("td.cron-spend");
		expect(cells.length).toBe(1);
		expect(cells[0].textContent).toBe("—");
	});
});
