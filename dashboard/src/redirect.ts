// Dashboard auto-redirect rule (solti-oss spec §5.3, decision B-2):
// after authentication, whenever the dashboard loads `/` or `/orgs`, if
// the authenticated user is a member of exactly 1 org and that org has
// exactly 1 project, redirect directly to /org/{orgId}/project/{projectId}.
// Deep links and multi-org/multi-project users are never redirected; the
// rule is re-evaluated on every / and /orgs load.

import type { Summary } from "./api";

/**
 * resolveRedirectPath returns the target of the §5.3 auto-redirect for a
 * summary payload, or null when no redirect applies.
 */
export function resolveRedirectPath(summary: Summary | null | undefined): string | null {
	if (!summary || !Array.isArray(summary.orgs)) return null;
	if (summary.orgs.length !== 1) return null;
	const org = summary.orgs[0];
	if (!org || !Array.isArray(org.projects)) return null;
	if (org.projects.length !== 1) return null;
	const project = org.projects[0];
	if (!org.id || !project?.id) return null;
	return `/org/${org.id}/project/${project.id}`;
}
