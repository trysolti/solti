// ProjectPage — the deep-link target /org/{orgId}/project/{projectId}
// (spec §5.3): the project workspace shell linking the sessions (§7.1)
// and cron (§9) views.

import { Link, useParams } from "react-router-dom";

export function ProjectPage() {
	const { orgId, projectId } = useParams<{ orgId: string; projectId: string }>();
	return (
		<main>
			<h1>Project {projectId}</h1>
			<p>org {orgId}</p>
			<nav>
				<Link to={`/org/${orgId}/project/${projectId}/sessions`}>Sessions</Link>
				{" · "}
				<Link to={`/org/${orgId}/project/${projectId}/crons`}>Cron sessions</Link>
			</nav>
		</main>
	);
}
