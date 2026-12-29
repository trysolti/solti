// App — the solti-dashboard shell (solti-oss spec §2, §5.3).
// Routes: / and /orgs run through SummaryRoute (the 1-org/1-project
// auto-redirect guard); deep links to /org/:orgId/project/:projectId
// render directly and are never redirected.

import { Routes, Route, Navigate, useNavigate } from "react-router-dom";
import { useState } from "react";
import { SummaryRoute } from "./SummaryRoute";
import { LoginPage } from "./pages/LoginPage";
import { ProjectPage } from "./pages/ProjectPage";
import { OrgsPage } from "./pages/OrgsPage";
import { SessionsPage } from "./pages/SessionsPage";
import { SessionChatPage } from "./pages/SessionChatPage";
import { CronPage } from "./CronPage";

function HomeShell() {
	return (
		<main>
			<h1>Solti</h1>
			<p>No redirect applied: your account spans multiple orgs or projects.</p>
			<nav>
				<a href="/orgs">Orgs</a>
			</nav>
		</main>
	);
}

export function App() {
	const [loggedIn, setLoggedIn] = useState(() => !!localStorage.getItem("solti.access_token"));
	const navigate = useNavigate();

	function handleLogin() {
		setLoggedIn(true);
		navigate("/", { replace: true });
	}

	return (
		<Routes>
			<Route
				path="/login"
				element={loggedIn ? <Navigate to="/" replace /> : <LoginPage onLogin={handleLogin} />}
			/>
			<Route
				path="/"
				element={
					loggedIn ? (
						<SummaryRoute>
							<HomeShell />
						</SummaryRoute>
					) : (
						<Navigate to="/login" replace />
					)
				}
			/>
			<Route
				path="/orgs"
				element={
					loggedIn ? (
						<SummaryRoute>
							<OrgsPage />
						</SummaryRoute>
					) : (
						<Navigate to="/login" replace />
					)
				}
			/>
			{/* Deep link targets — never auto-redirected (§5.3). */}
			<Route
				path="/org/:orgId/project/:projectId"
				element={loggedIn ? <ProjectPage /> : <Navigate to="/login" replace />}
			/>
			<Route
				path="/org/:orgId/project/:projectId/sessions"
				element={loggedIn ? <SessionsPage /> : <Navigate to="/login" replace />}
			/>
			{/* Tier-2 interactive session chat (§7.5): live viewer relay. */}
			<Route
				path="/org/:orgId/project/:projectId/sessions/:sessionId"
				element={loggedIn ? <SessionChatPage /> : <Navigate to="/login" replace />}
			/>
			<Route
				path="/org/:orgId/project/:projectId/crons"
				element={loggedIn ? <CronPage /> : <Navigate to="/login" replace />}
			/>
			<Route path="*" element={<Navigate to="/" replace />} />
		</Routes>
	);
}
