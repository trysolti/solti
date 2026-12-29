// API client for solti-api (solti-oss spec §4/§5.3). Same-origin calls —
// the dashboard is served behind the same host as the API in compose/
// helm (nginx proxy, §10.1); the Vite dev server proxies /v1 and /auth.

const ACCESS_KEY = "solti.access_token";
const REFRESH_KEY = "solti.refresh_token";

export function storeTokens(accessToken: string, refreshToken: string): void {
	localStorage.setItem(ACCESS_KEY, accessToken);
	localStorage.setItem(REFRESH_KEY, refreshToken);
}

export function clearTokens(): void {
	localStorage.removeItem(ACCESS_KEY);
	localStorage.removeItem(REFRESH_KEY);
}

export function accessToken(): string | null {
	return localStorage.getItem(ACCESS_KEY);
}

export async function login(email: string, password: string): Promise<void> {
	const res = await fetch("/v1/auth/login", {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify({ email, password }),
	});
	if (!res.ok) {
		throw new Error(`login failed (${res.status})`);
	}
	const body = (await res.json()) as { access_token: string; refresh_token: string };
	storeTokens(body.access_token, body.refresh_token);
}

export interface SummaryProject {
	id: string;
	slug: string;
	name: string;
}

export interface SummaryOrg {
	id: string;
	slug: string;
	name: string;
	role: string;
	projects: SummaryProject[];
}

export interface Summary {
	user: { id: string; email: string; display_name?: string };
	orgs: SummaryOrg[];
}

export async function meSummary(): Promise<Summary> {
	const token = accessToken();
	const res = await fetch("/v1/me/summary", {
		headers: token ? { Authorization: `Bearer ${token}` } : undefined,
	});
	if (!res.ok) {
		throw new Error(`/v1/me/summary failed (${res.status})`);
	}
	return (await res.json()) as Summary;
}

// --- Cron agent sessions (§9.3) ---

export interface CronSession {
	id: string;
	project_id: string;
	name: string;
	schedule_cron: string;
	schedule_tz: string;
	concurrency_policy: string;
	workspace_mode: string;
	webhook_url?: string;
	// W12 budget guardrails (§9.4).
	monthly_budget_usd?: number;
	disable_after_failures?: number;
	failure_streak?: number;
	precheck_url?: string;
	disabled_reason?: string;
	// W14 §9.5 immediate push policy.
	notify?: string;
	enabled: boolean;
	next_run_at: string;
	last_run_at?: string;
	skipped_count: number;
	created_at: string;
}

export interface CronRun {
	id: string;
	cron_session_id: string;
	agent_session_id?: string;
	trigger: string;
	state: string;
	agent_session_state?: string;
	skip_reason?: string;
	exit_reason?: string;
	// W14 §9.5 run digest artifact (absent while in flight).
	summary?: CronRunSummary;
	started_at?: string;
	finished_at?: string;
	created_at: string;
}

// CronRunSummary is the run digest the scheduler writes at the run's
// terminal transition (§9.5).
export interface CronRunSummary {
	last_assistant_message?: string;
	exit_state?: string;
	exit_reason?: string;
	duration_s?: number;
	cost?: { vm_usd?: number; tokens_usd?: number; total_usd?: number; tokens_provenance?: string };
	agent_session_id?: string;
	skip_reason?: string;
	failure_reason?: string;
	links?: { transcript?: string; cron_run?: string };
}

function authHeaders(): HeadersInit {
	const token = accessToken();
	return token ? { Authorization: `Bearer ${token}` } : {};
}

async function apiCall<T>(path: string, init?: RequestInit): Promise<T> {
	const res = await fetch(path, {
		...init,
		headers: { ...authHeaders(), ...(init?.headers ?? {}) },
	});
	if (!res.ok) {
		let detail = "";
		try {
			const body = (await res.json()) as { error?: string };
			detail = body.error ?? "";
		} catch {
			// non-JSON error body
		}
		throw new Error(`${init?.method ?? "GET"} ${path} failed (${res.status})${detail ? `: ${detail}` : ""}`);
	}
	if (res.status === 204) return undefined as T;
	return (await res.json()) as T;
}

export function listCronSessions(orgId: string, projectId: string): Promise<CronSession[]> {
	return apiCall<CronSession[]>(`/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions`);
}

export function listCronRuns(orgId: string, projectId: string, cronId: string): Promise<CronRun[]> {
	return apiCall<CronRun[]>(`/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions/${cronId}/runs`);
}

export function createCronSession(
	orgId: string,
	projectId: string,
	body: {
		name: string;
		schedule_cron: string;
		schedule_tz?: string;
		template: { prompt: string; image?: string; env?: Record<string, string>; timeout_seconds?: number; budget_usd?: number };
		concurrency_policy?: string;
		workspace_mode?: string;
		webhook_url?: string;
		monthly_budget_usd?: number;
		disable_after_failures?: number;
		precheck_url?: string;
		notify?: string;
	},
): Promise<CronSession & { webhook_secret?: string }> {
	return apiCall(`/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions`, {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify(body),
	});
}

export function patchCronSession(
	orgId: string,
	projectId: string,
	cronId: string,
	body: { enabled?: boolean; monthly_budget_usd?: number; disable_after_failures?: number; precheck_url?: string; notify?: string },
): Promise<CronSession> {
	return apiCall(`/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions/${cronId}`, {
		method: "PATCH",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify(body),
	});
}

export function deleteCronSession(orgId: string, projectId: string, cronId: string): Promise<void> {
	return apiCall<void>(`/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions/${cronId}`, {
		method: "DELETE",
	});
}

export function triggerCronSession(orgId: string, projectId: string, cronId: string): Promise<CronRun> {
	return apiCall<CronRun>(`/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions/${cronId}/trigger`, {
		method: "POST",
	});
}

// Transcript URL for a run (the API 302s to a presigned GET; the
// browser follows it — download in a new tab).
export function cronRunTranscriptUrl(orgId: string, projectId: string, cronId: string, runId: string): string {
	return `/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions/${cronId}/runs/${runId}/transcript`;
}

// --- Month-to-date spend (§9.3/§9.4) ---

// CronSpend is the GET .../cron-agent-sessions/{id}/spend aggregate: the
// monthly-cap check's own numbers over the UTC calendar-month window.
export interface CronSpend {
	month_start: string;
	budget_usd?: number | null;
	month_to_date_usd: { vm_usd: number; tokens_usd: number; total_usd: number };
	runs_count: number;
	skipped_count: number;
}

export function getCronSessionSpend(orgId: string, projectId: string, cronId: string): Promise<CronSpend> {
	return apiCall<CronSpend>(`/v1/orgs/${orgId}/projects/${projectId}/cron-agent-sessions/${cronId}/spend`);
}

// --- Agent sessions (§7.1) ---

export interface AgentSession {
	id: string;
	project_id: string;
	state: string;
	template?: { prompt?: string; image?: string };
	error?: string;
	started_at?: string;
	finished_at?: string;
	created_at: string;
}

export interface AgentSessionCreateInput {
	prompt: string;
	image?: string;
	entrypoint?: string[];
	args?: string[];
	budget_usd?: number;
	timeout_seconds?: number;
}

export function listAgentSessions(orgId: string, projectId: string): Promise<AgentSession[]> {
	return apiCall<AgentSession[]>(`/v1/orgs/${orgId}/projects/${projectId}/agent-sessions`);
}

export function createAgentSession(orgId: string, projectId: string, input: AgentSessionCreateInput): Promise<AgentSession> {
	// POST .../agent-sessions takes the §6.2 template directly.
	return apiCall<AgentSession>(`/v1/orgs/${orgId}/projects/${projectId}/agent-sessions`, {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify(input),
	});
}

// --- Tier-2 viewer chat (§7.5 contract ladder tier 2, protocol v2) ---
//
// The dashboard connects to the §7.3 viewer relay (same origin `/view`,
// nginx proxies to the session-gateway) with `?session=<id>` and the
// access JWT; frames are the §7.5 chat records relayed end-to-end
// between the viewer and the in-container tier-2 host. The harness
// assigns seqs (message.completed = the next chat.jsonl line), serves
// `sync {fromSeq}` replays from the transcript, and answers ping.

export const CHAT_PROTOCOL_VERSION = 2;

export type ChatBlock =
	| { type: "text"; text: string }
	| { type: "image"; ref: string; mime?: string }
	| { type: "file"; ref: string; name?: string };

export interface ChatUsage {
	input: number;
	output: number;
	cacheRead?: number;
	cacheWrite?: number;
	reasoning?: number;
	totalTokens: number;
	cost?: { total: number; totalFromProvider?: boolean };
	provenance: "measured" | "estimated";
}

export type ChatFrame =
	| { type: "session.state"; status: string; turnState?: string; idleDeadlineAt?: string; model?: string; protocol_version?: number; chat_format_version?: number }
	| { type: "message.accepted"; seq: number }
	| { type: "message.delta"; seq: number; delta: string }
	| { type: "message.completed"; seq: number; role: "user" | "assistant"; content: { blocks: ChatBlock[] }; usage: ChatUsage | null }
	| { type: "tool.update"; seq: number; tool: string; phase: "start" | "update" | "end"; summary?: string }
	| { type: "usage"; scope?: string; input?: number; output?: number; totalTokens?: number; provenance?: string }
	| { type: "pong" }
	| { type: "error"; code: string; message: string };

export function parseChatFrame(raw: string): ChatFrame | null {
	try {
		const frame = JSON.parse(raw) as ChatFrame;
		return typeof frame.type === "string" ? frame : null;
	} catch {
		return null;
	}
}

// viewerChatSocketURL builds the §7.3 viewer relay URL for one session
// (browser WebSocket cannot set Authorization headers → ?token=, the
// documented gateway fallback).
export function viewerChatSocketURL(sessionId: string, token: string): string {
	const proto = location.protocol === "https:" ? "wss" : "ws";
	return `${proto}://${location.host}/view?session=${encodeURIComponent(sessionId)}&token=${encodeURIComponent(token)}`;
}

// parseListField accepts a JSON array string or a comma-separated list
// (the §6.3 entrypoint/args overrides are string arrays).
export function parseListField(raw: string): string[] | undefined {
	const trimmed = raw.trim();
	if (!trimmed) return undefined;
	if (trimmed.startsWith("[")) {
		const parsed = JSON.parse(trimmed) as unknown;
		if (!Array.isArray(parsed) || parsed.some((v) => typeof v !== "string")) {
			throw new Error("expected a JSON array of strings");
		}
		return parsed as string[];
	}
	return trimmed
		.split(",")
		.map((part) => part.trim())
		.filter((part) => part !== "");
}
