// ProjectPage — the deep-link target /org/{orgId}/project/{projectId}
// (spec §5.3). The project workspace (sessions, crons, estimated cloud
// cost — spec §11) lands with the dashboard build-out; the shell proves
// the route contract now.

import { useParams } from "react-router-dom";

export function ProjectPage() {
	const { orgId, projectId } = useParams<{ orgId: string; projectId: string }>();
	return (
		<main>
			<h1>Project {projectId}</h1>
			<p>org {orgId}</p>
		</main>
	);
}
