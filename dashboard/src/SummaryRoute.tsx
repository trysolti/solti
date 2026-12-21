// SummaryRoute — route guard implementing the §5.3 auto-redirect: on
// every mount of `/` or `/orgs` it fetches GET /v1/me/summary and
// navigates to /org/{orgId}/project/{projectId} when exactly 1 org and
// exactly 1 project exist for the user. Never redirects deep links or
// multi-org/multi-project users; renders the underlying page otherwise.

import { useEffect, useState, type ReactNode } from "react";
import { Navigate } from "react-router-dom";
import { meSummary, type Summary } from "./api";
import { resolveRedirectPath } from "./redirect";

export function SummaryRoute({ children }: { children: ReactNode }) {
	// State resets on unmount, so every `/` and `/orgs` load re-fetches
	// and re-evaluates the rule (§5.3: "evaluated on every load").
	const [summary, setSummary] = useState<Summary | null>(null);
	const [error, setError] = useState<string | null>(null);
	const [loading, setLoading] = useState(true);

	useEffect(() => {
		let alive = true;
		setLoading(true);
		setError(null);
		meSummary()
			.then((s) => {
				if (alive) setSummary(s);
			})
			.catch((e: unknown) => {
				if (alive) setError(e instanceof Error ? e.message : String(e));
			})
			.finally(() => {
				if (alive) setLoading(false);
			});
		return () => {
			alive = false;
		};
	}, []);

	if (loading) return <div className="loading">Loading…</div>;

	if (error) {
		// Unauthenticated or API unreachable: send to login. The guard
		// never redirects into the project route without a summary.
		if (/failed \(40[13]\)/.test(error)) {
			return <Navigate to="/login" replace />;
		}
		return (
			<div className="error">
				Failed to load summary: {error}
			</div>
		);
	}

	const redirect = resolveRedirectPath(summary);
	if (redirect) return <Navigate to={redirect} replace />;

	return <>{children}</>;
}
