// Component tests for the SummaryRoute guard (spec §5.3): `/` and
// `/orgs` loads evaluate the rule on every mount and navigate to
// /org/{orgId}/project/{projectId} exactly when the summary shows
// exactly 1 org with exactly 1 project. Deep links never redirect.
import { afterEach, describe, expect, it, vi } from "vitest";
import { render, screen, cleanup } from "@testing-library/react";
import { MemoryRouter, Routes, Route } from "react-router-dom";
import { SummaryRoute } from "./SummaryRoute";
import type { Summary } from "./api";

afterEach(() => {
	cleanup();
	vi.restoreAllMocks();
	localStorage.clear();
});

function summaryWith(orgCount: number, projectsPerOrg: number): Summary {
	return {
		user: { id: "u1", email: "admin@example.com" },
		orgs: Array.from({ length: orgCount }, (_, i) => ({
			id: `org${i + 1}`,
			slug: `org${i + 1}`,
			name: `Org ${i + 1}`,
			role: "org_admin",
			projects: Array.from({ length: projectsPerOrg }, (_, j) => ({
				id: `proj${i + 1}-${j + 1}`,
				slug: `proj${i + 1}-${j + 1}`,
				name: `Project ${i + 1}-${j + 1}`,
			})),
		})),
	};
}

function mockSummary(s: Summary) {
	return vi.spyOn(globalThis, "fetch").mockResolvedValue(
		new Response(JSON.stringify(s), { status: 200 }),
	);
}

function renderAt(path: string) {
	return render(
		<MemoryRouter initialEntries={[path]}>
			<Routes>
				<Route
					path="/"
					element={
						<SummaryRoute>
							<div>HOME-SHELL</div>
						</SummaryRoute>
					}
				/>
				<Route
					path="/orgs"
					element={
						<SummaryRoute>
							<div>ORGS-SHELL</div>
						</SummaryRoute>
					}
				/>
				<Route path="/org/:orgId/project/:projectId" element={<div>PROJECT-PAGE</div>} />
			</Routes>
		</MemoryRouter>,
	);
}

describe("SummaryRoute (spec §5.3)", () => {
	it("redirects / to /org/org1/project/proj1 for exactly 1 org / 1 project", async () => {
		mockSummary(summaryWith(1, 1));
		renderAt("/");
		await screen.findByText("PROJECT-PAGE");
		expect(screen.getByText("PROJECT-PAGE")).toBeTruthy();
	});

	it("redirects /orgs the same way", async () => {
		mockSummary(summaryWith(1, 1));
		renderAt("/orgs");
		await screen.findByText("PROJECT-PAGE");
	});

	it("stays on / when the org has 2 projects", async () => {
		mockSummary(summaryWith(1, 2));
		renderAt("/");
		await screen.findByText("HOME-SHELL");
		expect(screen.queryByText("PROJECT-PAGE")).toBeNull();
	});

	it("stays on / when the user has 2 orgs", async () => {
		mockSummary(summaryWith(2, 1));
		renderAt("/");
		await screen.findByText("HOME-SHELL");
	});

	it("re-evaluates on every load: a second mount re-fetches and a user who gained a project stops being redirected", async () => {
		const fetchMock = mockSummary(summaryWith(1, 1));
		const first = renderAt("/");
		await screen.findByText("PROJECT-PAGE");
		first.unmount();

		fetchMock.mockResolvedValue(new Response(JSON.stringify(summaryWith(1, 2)), { status: 200 }));
		renderAt("/");
		await screen.findByText("HOME-SHELL");
		expect(fetchMock).toHaveBeenCalledTimes(2);
	});

	it("sends the bearer token with the summary request", async () => {
		localStorage.setItem("solti.access_token", "jwt-token");
		const fetchMock = mockSummary(summaryWith(1, 1));
		renderAt("/");
		await screen.findByText("PROJECT-PAGE");
		const [, init] = fetchMock.mock.calls[0];
		expect((init as RequestInit).headers).toEqual({ Authorization: "Bearer jwt-token" });
	});

	it("sends to login on 401", async () => {
		vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response("nope", { status: 401 }));
		render(
			<MemoryRouter initialEntries={["/"]}>
				<Routes>
					<Route
						path="/"
						element={
							<SummaryRoute>
								<div>HOME-SHELL</div>
							</SummaryRoute>
						}
					/>
					<Route path="/login" element={<div>LOGIN-PAGE</div>} />
				</Routes>
			</MemoryRouter>,
		);
		await screen.findByText("LOGIN-PAGE");
	});

	it("renders an error, never a redirect, when the summary call fails with a network error", async () => {
		vi.spyOn(globalThis, "fetch").mockRejectedValue(new TypeError("network down"));
		renderAt("/");
		await screen.findByText(/network down/);
		expect(screen.queryByText("PROJECT-PAGE")).toBeNull();
	});
});
