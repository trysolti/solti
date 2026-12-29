// SessionsPage — the project's agent sessions (solti-oss spec §7.1):
// a minimal list (id + live state + prompt snippet) and the "New
// session" form POSTing the §6.2 template to POST .../agent-sessions.

import { useCallback, useEffect, useState } from "react";
import { Link, useParams } from "react-router-dom";
import {
	createAgentSession,
	listAgentSessions,
	parseListField,
	type AgentSession,
} from "../api";

// referenceImage is the §7.5 reference agent image (deploy/agent-image)
// — the documented default when a template omits `image`.
const referenceImage = "ghcr.io/solti-oss/agent-image:latest";

function fmtTime(iso?: string): string {
	if (!iso) return "—";
	return new Date(iso).toLocaleString();
}

export function SessionsPage() {
	const { orgId, projectId } = useParams<{ orgId: string; projectId: string }>();
	const [sessions, setSessions] = useState<AgentSession[] | null>(null);
	const [error, setError] = useState<string | null>(null);
	const [notice, setNotice] = useState<string | null>(null);
	const [showCreate, setShowCreate] = useState(false);

	const refresh = useCallback(async () => {
		if (!orgId || !projectId) return;
		try {
			const list = await listAgentSessions(orgId, projectId);
			setSessions(list);
			setError(null);
		} catch (e) {
			setError(e instanceof Error ? e.message : String(e));
		}
	}, [orgId, projectId]);

	useEffect(() => {
		void refresh();
	}, [refresh]);

	return (
		<main className="sessions-page">
			<h2>Agent sessions</h2>
			{error && <div className="error">{error}</div>}
			{notice && <div className="notice">{notice}</div>}
			<button onClick={() => setShowCreate((v) => !v)}>
				{showCreate ? "Close form" : "New session"}
			</button>
			{showCreate && orgId && projectId && (
				<CreateSessionForm
					orgId={orgId}
					projectId={projectId}
					onDone={async (created) => {
						setShowCreate(false);
						if (created) setNotice(`Session ${created.id} created (${created.state})`);
						await refresh();
					}}
					onError={(m) => setError(m)}
				/>
			)}
			{sessions === null && !error && <div className="loading">Loading…</div>}
			{sessions !== null && sessions.length === 0 && (
				<p>No agent sessions yet — create one to run an agent now.</p>
			)}
			{sessions !== null && sessions.length > 0 && (
				<table className="sessions-table">
					<thead>
						<tr>
							<th>Session</th>
							<th>State</th>
							<th>Prompt</th>
							<th>Created</th>
						</tr>
					</thead>
					<tbody>
						{sessions.map((s) => (
							<tr key={s.id} data-session-id={s.id}>
								<td>
									<Link to={`/org/${orgId}/project/${projectId}/sessions/${s.id}`}>{s.id}</Link>
								</td>
								<td className="session-state">{s.state}</td>
								<td>{s.template?.prompt ?? ""}</td>
								<td>{fmtTime(s.created_at)}</td>
							</tr>
						))}
					</tbody>
				</table>
			)}
		</main>
	);
}

export function CreateSessionForm({
	orgId,
	projectId,
	onDone,
	onError,
}: {
	orgId: string;
	projectId: string;
	onDone: (created: AgentSession | null) => void | Promise<void>;
	onError: (message: string) => void;
}) {
	const [prompt, setPrompt] = useState("");
	const [image, setImage] = useState("");
	const [entrypoint, setEntrypoint] = useState("");
	const [args, setArgs] = useState("");
	const [budget, setBudget] = useState("");
	const [timeoutSeconds, setTimeoutSeconds] = useState("");
	const [busy, setBusy] = useState(false);

	async function submit(e: React.FormEvent) {
		e.preventDefault();
		if (!prompt.trim()) {
			onError("prompt is required");
			return;
		}
		setBusy(true);
		try {
			let entrypointList: string[] | undefined;
			let argsList: string[] | undefined;
			try {
				entrypointList = parseListField(entrypoint);
				argsList = parseListField(args);
			} catch {
				onError("entrypoint/args must be a JSON array of strings or comma-separated");
				setBusy(false);
				return;
			}
			const budgetNum = budget.trim() === "" ? undefined : Number(budget);
			const timeoutNum = timeoutSeconds.trim() === "" ? undefined : Number(timeoutSeconds);
			if (budgetNum !== undefined && (Number.isNaN(budgetNum) || budgetNum < 0)) {
				onError("budget_usd must be a non-negative number");
				setBusy(false);
				return;
			}
			if (timeoutNum !== undefined && (Number.isNaN(timeoutNum) || timeoutNum <= 0)) {
				onError("timeout_seconds must be a positive number");
				setBusy(false);
				return;
			}
			const created = await createAgentSession(orgId, projectId, {
				prompt: prompt.trim(),
				image: image.trim() || undefined,
				entrypoint: entrypointList,
				args: argsList,
				budget_usd: budgetNum,
				timeout_seconds: timeoutNum,
			});
			setPrompt("");
			setImage("");
			setEntrypoint("");
			setArgs("");
			setBudget("");
			setTimeoutSeconds("");
			await onDone(created);
		} catch (err) {
			onError(err instanceof Error ? err.message : String(err));
		} finally {
			setBusy(false);
		}
	}

	return (
		<form className="session-create" onSubmit={submit}>
			<label>
				Prompt <textarea aria-label="Prompt" value={prompt} onChange={(e) => setPrompt(e.target.value)} />
			</label>
			<label>
				Image{" "}
				<input aria-label="Image" value={image} onChange={(e) => setImage(e.target.value)} placeholder={referenceImage} />
			</label>
			<label>
				Entrypoint{" "}
				<input
					aria-label="Entrypoint"
					value={entrypoint}
					onChange={(e) => setEntrypoint(e.target.value)}
					placeholder='optional, e.g. ["claude"] or claude, --verbose'
				/>
			</label>
			<label>
				Args{" "}
				<input
					aria-label="Args"
					value={args}
					onChange={(e) => setArgs(e.target.value)}
					placeholder='optional, e.g. ["--dangerously-skip-permissions"] or --yes'
				/>
			</label>
			<label>
				Per-run budget USD{" "}
				<input aria-label="Per-run budget USD" value={budget} onChange={(e) => setBudget(e.target.value)} placeholder="optional, e.g. 0.5" />
			</label>
			<label>
				Timeout seconds{" "}
				<input aria-label="Timeout seconds" value={timeoutSeconds} onChange={(e) => setTimeoutSeconds(e.target.value)} placeholder="optional, e.g. 3600" />
			</label>
			<button type="submit" disabled={busy}>
				{busy ? "Creating…" : "Create session"}
			</button>
		</form>
	);
}
