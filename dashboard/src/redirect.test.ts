// Unit tests for the dashboard auto-redirect rule (solti-oss spec §5.3).
import { describe, expect, it } from "vitest";
import { resolveRedirectPath } from "./redirect";
import type { Summary } from "./api";

function summary(orgs: { id: string; projects: string[] }[]): Summary {
	return {
		user: { id: "u1", email: "admin@example.com" },
		orgs: orgs.map((o) => ({
			id: o.id,
			slug: o.id,
			name: o.id,
			role: "org_admin",
			projects: o.projects.map((p) => ({ id: p, slug: p, name: p })),
		})),
	};
}

describe("resolveRedirectPath (spec §5.3)", () => {
	it("redirects exactly-1-org-exactly-1-project to the project route", () => {
		expect(resolveRedirectPath(summary([{ id: "org1", projects: ["proj1"] }]))).toBe(
			"/org/org1/project/proj1",
		);
	});

	it("does not redirect when the org has 2 projects", () => {
		expect(resolveRedirectPath(summary([{ id: "org1", projects: ["proj1", "proj2"] }]))).toBeNull();
	});

	it("does not redirect when the user has 2 orgs", () => {
		expect(
			resolveRedirectPath(
				summary([
					{ id: "org1", projects: ["proj1"] },
					{ id: "org2", projects: ["proj2"] },
				]),
			),
		).toBeNull();
	});

	it("does not redirect with zero orgs", () => {
		expect(resolveRedirectPath(summary([]))).toBeNull();
	});

	it("does not redirect with zero projects", () => {
		expect(resolveRedirectPath(summary([{ id: "org1", projects: [] }]))).toBeNull();
	});

	it("never redirects on a null/undefined summary", () => {
		expect(resolveRedirectPath(null)).toBeNull();
		expect(resolveRedirectPath(undefined)).toBeNull();
	});

	it("tolerates a malformed payload (missing project id)", () => {
		const s = summary([{ id: "org1", projects: ["proj1"] }]);
		s.orgs[0].projects[0].id = "";
		expect(resolveRedirectPath(s)).toBeNull();
	});

	it("a user who later gains a second project stops being redirected", () => {
		const one = summary([{ id: "org1", projects: ["proj1"] }]);
		expect(resolveRedirectPath(one)).toBe("/org/org1/project/proj1");
		one.orgs[0].projects.push({ id: "proj2", slug: "proj2", name: "proj2" });
		expect(resolveRedirectPath(one)).toBeNull();
	});
});
