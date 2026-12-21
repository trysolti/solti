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
