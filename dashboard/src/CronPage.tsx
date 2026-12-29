// CronPage — the project's cron agent session views (solti-oss spec §9,
// W5 deferred note): definitions list with pause/resume/trigger/delete,
// per-definition runs, and transcript links (the API 302s to a presigned
// chat.jsonl GET).

import { useCallback, useEffect, useState } from "react";
import { useParams } from "react-router-dom";
import {
	createCronSession,
	deleteCronSession,
	getCronSessionSpend,
	listCronRuns,
	listCronSessions,
	patchCronSession,
	triggerCronSession,
	cronRunTranscriptUrl,
	type CronRun,
	type CronSession,
	type CronSpend,
} from "./api";

function fmtTime(iso?: string): string {
	if (!iso) return "—";
	return new Date(iso).toLocaleString();
}

// runSummaryCell renders the §9.5 run digest one-liner: the last
// assistant message snippet (title attribute carries the full text).
function runSummaryCell(r: CronRun): string {
	const s = r.summary;
	if (!s) return "—";
	const text = s.last_assistant_message ?? "";
	const snippet = text.length > 60 ? text.slice(0, 59) + "…" : text;
	const cost = s.cost?.total_usd;
	return snippet + (cost != null ? (snippet ? " · " : "") + `$${cost.toFixed(4)}` : "");
}

export function CronPage() {
	const { orgId, projectId } = useParams<{ orgId: string; projectId: string }>();
	const [sessions, setSessions] = useState<CronSession[] | null>(null);
	const [selected, setSelected] = useState<string | null>(null);
	const [runs, setRuns] = useState<CronRun[]>([]);
	const [error, setError] = useState<string | null>(null);
	const [notice, setNotice] = useState<string | null>(null);
	const [showCreate, setShowCreate] = useState(false);
	// Month-to-date spend per definition (§9.3 spend endpoint, §9.4
	// numbers); absent entry = endpoint unavailable → the column shows
	// the graceful N/A.
	const [spend, setSpend] = useState<Record<string, CronSpend>>({});

	const refresh = useCallback(async () => {
		if (!orgId || !projectId) return;
		try {
			const list = await listCronSessions(orgId, projectId);
			setSessions(list);
			setError(null);
			// Month-to-date spend for each definition, in parallel; a
			// failure leaves that row's N/A in place without breaking the
			// list (the spend column is best-effort).
			const results = await Promise.allSettled(
				list.map((c) => getCronSessionSpend(orgId, projectId, c.id)),
			);
			const next: Record<string, CronSpend> = {};
			results.forEach((res, i) => {
				if (res.status === "fulfilled") next[list[i].id] = res.value;
			});
			setSpend(next);
		} catch (e) {
			setError(e instanceof Error ? e.message : String(e));
		}
	}, [orgId, projectId]);

	useEffect(() => {
		void refresh();
	}, [refresh]);

	// Runs of the selected definition refresh on selection.
	useEffect(() => {
		if (!orgId || !projectId || !selected) {
			setRuns([]);
			return;
		}
		let alive = true;
		listCronRuns(orgId, projectId, selected)
			.then((r) => {
				if (alive) setRuns(r);
			})
			.catch((e) => {
				if (alive) setError(e instanceof Error ? e.message : String(e));
			});
		return () => {
			alive = false;
		};
	}, [orgId, projectId, selected]);

	async function act(fn: () => Promise<unknown>, note: string) {
		try {
			await fn();
			setNotice(note);
			setError(null);
			await refresh();
		} catch (e) {
			setError(e instanceof Error ? e.message : String(e));
			setNotice(null);
		}
	}

	return (
		<main className="cron-page">
			<h2>Cron agent sessions</h2>
			{error && <div className="error">{error}</div>}
			{notice && <div className="notice">{notice}</div>}
			<button onClick={() => setShowCreate((v) => !v)}>
				{showCreate ? "Close form" : "New cron session"}
			</button>
			{showCreate && orgId && projectId && (
				<CreateCronForm
					orgId={orgId}
					projectId={projectId}
					onDone={async (created) => {
						setShowCreate(false);
						const secret = (created as (CronSession & { webhook_secret?: string }) | null)?.webhook_secret;
						if (created) {
							setNotice(
								secret
									? `Created ${created.name} — webhook secret (shown once): ${secret}`
									: `Created ${created.name}`,
							);
						}
						await refresh();
					}}
					onError={(m) => setError(m)}
				/>
			)}
			{sessions?.some((c) => c.disabled_reason) && (
				<div className="notice cron-disabled-banner" role="status">
					{"Auto-disabled by the budget guardrails ("}
					{sessions
						.filter((c) => c.disabled_reason)
						.map((c) => `${c.name}: ${c.disabled_reason}`)
						.join(", ")}
					{") — re-enable with Resume."}
				</div>
			)}
			{sessions === null && !error && <div className="loading">Loading…</div>}
			{sessions !== null && sessions.length === 0 && (
				<p>No cron sessions yet — create one to run agents on a schedule.</p>
			)}
			{sessions !== null && sessions.length > 0 && (
				<table className="cron-table">
					<thead>
						<tr>
							<th>Name</th>
							<th>Schedule</th>
							<th>TZ</th>
							<th>Enabled</th>
							<th>Next run</th>
							<th>Skipped</th>
							<th>Fail streak</th>
							<th>Monthly cap</th>
							<th>Month to date</th>
							<th>Actions</th>
						</tr>
					</thead>
					<tbody>
						{sessions.map((c) => (
							<CronRow
								key={c.id}
								session={c}
								spend={spend[c.id]}
								selected={selected === c.id}
								onSelect={() => setSelected(selected === c.id ? null : c.id)}
								orgId={orgId!}
								projectId={projectId!}
								act={act}
							/>
						))}
					</tbody>
				</table>
			)}
			{selected && (
				<section className="cron-runs">
					<h3>Runs</h3>
					{runs.length === 0 ? (
						<p>No runs yet.</p>
					) : (
						<table className="run-table">
							<thead>
								<tr>
									<th>Run</th>
									<th>Trigger</th>
									<th>State</th>
									<th>Live state</th>
									<th>Skip / exit reason</th>
									<th>Summary</th>
									<th>Started</th>
									<th>Finished</th>
									<th>Transcript</th>
								</tr>
							</thead>
							<tbody>
								{runs.map((r) => (
									<tr key={r.id}>
										<td>{r.id}</td>
										<td>{r.trigger}</td>
										<td>{r.state}</td>
										<td>{r.agent_session_state ?? "—"}</td>
								<td>{r.skip_reason ?? r.exit_reason ?? ""}</td>
										<td className="run-summary">{runSummaryCell(r)}</td>
										<td>{fmtTime(r.started_at)}</td>
										<td>{fmtTime(r.finished_at)}</td>
										<td>
											{r.agent_session_id && (
												<a
													href={cronRunTranscriptUrl(orgId!, projectId!, r.cron_session_id, r.id)}
													target="_blank"
													rel="noreferrer"
												>
													chat.jsonl
												</a>
											)}
										</td>
									</tr>
								))}
							</tbody>
						</table>
					)}
				</section>
			)}
		</main>
	);
}

function CronRow({
	session,
	spend,
	selected,
	onSelect,
	orgId,
	projectId,
	act,
}: {
	session: CronSession;
	spend?: CronSpend;
	selected: boolean;
	onSelect: () => void;
	orgId: string;
	projectId: string;
	act: (fn: () => Promise<unknown>, note: string) => Promise<void>;
}) {
	return (
		<tr className={selected ? "selected" : ""} data-cron-id={session.id}>
			<td>
				<button className="link" onClick={onSelect}>
					{session.name}
				</button>
			</td>
			<td>{session.schedule_cron}</td>
			<td>{session.schedule_tz}</td>
			<td>{session.enabled ? "yes" : "no"}</td>
			<td>{fmtTime(session.next_run_at)}</td>
			<td>{session.skipped_count}</td>
			<td>{session.failure_streak ?? 0}</td>
			<td>{session.monthly_budget_usd != null ? `$${session.monthly_budget_usd}/mo` : "—"}</td>
			<td className="cron-spend">{spend ? `$${spend.month_to_date_usd.total_usd.toFixed(2)}` : "—"}</td>
			<td>
				<button
					onClick={() =>
						act(
							() => patchCronSession(orgId, projectId, session.id, { enabled: !session.enabled }),
							session.enabled ? `Paused ${session.name}` : `Resumed ${session.name}`,
						)
					}
				>
					{session.enabled ? "Pause" : "Resume"}
				</button>{" "}
				<button
					onClick={() =>
						act(
							() => triggerCronSession(orgId, projectId, session.id),
							`Triggered a run of ${session.name}`,
						)
					}
				>
					Trigger
				</button>{" "}
				<button
					onClick={() => {
						if (window.confirm(`Delete cron session "${session.name}"? Active runs will be canceled.`)) {
							void act(
								() => deleteCronSession(orgId, projectId, session.id),
								`Deleted ${session.name}`,
							);
						}
					}}
				>
					Delete
				</button>
			</td>
		</tr>
	);
}

function CreateCronForm({
	orgId,
	projectId,
	onDone,
	onError,
}: {
	orgId: string;
	projectId: string;
	onDone: (created: CronSession | null) => void | Promise<void>;
	onError: (message: string) => void;
}) {
	const [name, setName] = useState("");
	const [schedule, setSchedule] = useState("");
	const [tz, setTz] = useState("UTC");
	const [prompt, setPrompt] = useState("");
	const [image, setImage] = useState("");
	const [policy, setPolicy] = useState("forbid");
	const [workspace, setWorkspace] = useState("ephemeral");
	const [webhook, setWebhook] = useState("");
	const [budget, setBudget] = useState("");
	const [monthlyBudget, setMonthlyBudget] = useState("");
	const [disableAfter, setDisableAfter] = useState("");
	const [precheck, setPrecheck] = useState("");
	const [notify, setNotify] = useState("failure_only");
	const [busy, setBusy] = useState(false);

	async function submit(e: React.FormEvent) {
		e.preventDefault();
		if (!name || !schedule || !prompt) {
			onError("name, schedule and prompt are required");
			return;
		}
		setBusy(true);
		try {
			const created = await createCronSession(orgId, projectId, {
				name,
				schedule_cron: schedule,
				schedule_tz: tz,
				concurrency_policy: policy,
				workspace_mode: workspace,
				webhook_url: webhook || undefined,
				monthly_budget_usd: monthlyBudget ? Number(monthlyBudget) : undefined,
				disable_after_failures: disableAfter ? Number(disableAfter) : undefined,
				precheck_url: precheck || undefined,
				notify,
				template: {
					prompt,
					image: image || undefined,
					timeout_seconds: 3600,
					budget_usd: budget ? Number(budget) : undefined,
				},
			});
			setName("");
			setSchedule("");
			setPrompt("");
			setImage("");
			setWebhook("");
			setBudget("");
			setMonthlyBudget("");
			setDisableAfter("");
			setPrecheck("");
			setNotify("failure_only");
			await onDone(created);
		} catch (err) {
			onError(err instanceof Error ? err.message : String(err));
		} finally {
			setBusy(false);
		}
	}

	return (
		<form className="cron-create" onSubmit={submit}>
			<label>
				Name <input value={name} onChange={(e) => setName(e.target.value)} placeholder="nightly-cleanup" />
			</label>
			<label>
				Schedule{" "}
				<input value={schedule} onChange={(e) => setSchedule(e.target.value)} placeholder="*/5 * * * *" />
			</label>
			<label>
				Timezone <input value={tz} onChange={(e) => setTz(e.target.value)} />
			</label>
			<label>
				Prompt <textarea value={prompt} onChange={(e) => setPrompt(e.target.value)} />
			</label>
			<label>
				Image <input value={image} onChange={(e) => setImage(e.target.value)} placeholder="optional" />
			</label>
			<label>
				Concurrency{" "}
				<select value={policy} onChange={(e) => setPolicy(e.target.value)}>
					<option value="forbid">forbid</option>
					<option value="allow">allow</option>
					<option value="replace">replace</option>
				</select>
			</label>
			<label>
				Workspace{" "}
				<select value={workspace} onChange={(e) => setWorkspace(e.target.value)}>
					<option value="ephemeral">ephemeral</option>
					<option value="persistent">persistent</option>
				</select>
			</label>
			<label>
				Webhook URL <input value={webhook} onChange={(e) => setWebhook(e.target.value)} placeholder="optional" />
			</label>
			<label>
				Per-run budget USD <input aria-label="Per-run budget USD" value={budget} onChange={(e) => setBudget(e.target.value)} placeholder="optional, e.g. 0.5" />
			</label>
			<label>
				Monthly budget USD <input aria-label="Monthly budget USD" value={monthlyBudget} onChange={(e) => setMonthlyBudget(e.target.value)} placeholder="optional, e.g. 25" />
			</label>
			<label>
				Disable after N failures <input aria-label="Disable after N failures" value={disableAfter} onChange={(e) => setDisableAfter(e.target.value)} placeholder="optional, e.g. 3" />
			</label>
			<label>
				Precheck URL <input value={precheck} onChange={(e) => setPrecheck(e.target.value)} placeholder="optional http(s) gate" />
			</label>
			<label>
				Notify{" "}
				<select aria-label="Notify" value={notify} onChange={(e) => setNotify(e.target.value)}>
					<option value="failure_only">failure_only</option>
					<option value="always">always</option>
					<option value="off">off</option>
				</select>
			</label>
			<button type="submit" disabled={busy}>
				{busy ? "Creating…" : "Create"}
			</button>
		</form>
	);
}
