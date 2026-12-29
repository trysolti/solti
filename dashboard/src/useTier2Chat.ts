// useTier2Chat — the dashboard's tier-2 viewer chat client (§7.5 tier
// 2): one §7.3 viewer WebSocket to the session-gateway /view relay,
// the §7.5 chat records reduced into a renderable transcript.
//
// Protocol discipline (ported from v3 chat-protocol.md):
//   - connect → first frame is session.state (carries the negotiated
//     protocol_version/chat_format_version),
//   - send `sync {fromSeq: <last rendered>}` after every (re)connect —
//     the replay arrives as authoritative message.completed records,
//   - deltas are ADVISORY (render the streaming bubble; completed
//     replaces it), completed is authoritative (render by seq),
//   - tool.update chips are ephemeral, never persisted,
//   - ping every 30s (transport keepalive only), reconnect with
//     backoff, re-sync with the last seen seq.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
	CHAT_PROTOCOL_VERSION,
	accessToken,
	parseChatFrame,
	viewerChatSocketURL,
	type ChatBlock,
	type ChatFrame,
	type ChatUsage,
} from "./api";

export interface TranscriptEntry {
	seq: number;
	role: "user" | "assistant";
	blocks: ChatBlock[];
	usage: ChatUsage | null;
}

export type TurnState = "turn_running" | "idle" | "unknown";

export interface ToolChip {
	tool: string;
	phase: string;
	summary: string;
}

export interface ChatStatus {
	connected: boolean;
	status: string;
	turnState: TurnState;
	model: string;
	protocolVersion: number | null;
	error: string | null;
}

interface Reduced {
	entries: TranscriptEntry[];
	streaming: { seq: number; text: string } | null;
	toolChips: ToolChip[];
}

/**
 * Reduce one frame into the transcript state. Entries are keyed by seq
 * (authoritative); a completed replaces any prior entry with the same
 * seq (replays overlap live delivery — render-by-seq tolerates it).
 */
export function reduceFrame(state: Reduced, frame: ChatFrame): Reduced {
	switch (frame.type) {
		case "message.completed": {
			const entry: TranscriptEntry = {
				seq: frame.seq,
				role: frame.role,
				blocks: frame.content?.blocks ?? [],
				usage: frame.usage ?? null,
			};
			const entries = [...state.entries.filter((e) => e.seq !== entry.seq), entry].sort((a, b) => a.seq - b.seq);
			return { ...state, entries, streaming: null };
		}
		case "message.delta": {
			// Deltas are advisory: they carry the seq of the message being
			// produced; completed supersedes the whole bubble.
			const prev = state.streaming && state.streaming.seq === frame.seq ? state.streaming.text : "";
			return { ...state, streaming: { seq: frame.seq, text: prev + frame.delta } };
		}
		case "tool.update": {
			if (frame.phase === "end") {
				return { ...state, toolChips: state.toolChips.filter((c) => c.tool !== frame.tool) };
			}
			const others = state.toolChips.filter((c) => c.tool !== frame.tool);
			return {
				...state,
				toolChips: [...others, { tool: frame.tool, phase: frame.phase, summary: frame.summary ?? "" }],
			};
		}
		default:
			return state;
	}
}

const PING_INTERVAL = 30_000;
const RECONNECT_MAX = 15_000;

export function useTier2Chat(sessionId: string | undefined): {
	state: Reduced;
	status: ChatStatus;
	send: (text: string) => void;
	retry: () => void;
} {
	const [reduced, setReduced] = useState<Reduced>({ entries: [], streaming: null, toolChips: [] });
	const [status, setStatus] = useState<ChatStatus>({
		connected: false,
		status: "connecting",
		turnState: "unknown",
		model: "",
		protocolVersion: null,
		error: null,
	});
	const lastSeqRef = useRef(0);
	const retryRef = useRef(0);
	const [attempt, setAttempt] = useState(0);

	const send = useCallback((text: string) => {
		wsRef.current?.send(JSON.stringify({ type: "send", text }));
	}, []);
	const retry = useCallback(() => setAttempt((a) => a + 1), []);

	const wsRef = useRef<WebSocket | null>(null);

	useEffect(() => {
		if (!sessionId) return;
		const token = accessToken();
		if (!token) {
			setStatus((s) => ({ ...s, error: "not signed in" }));
			return;
		}
		let closed = false;
		let ws: WebSocket | null = null;
		let pingTimer: ReturnType<typeof setInterval> | null = null;
		let reconnectTimer: ReturnType<typeof setTimeout> | null = null;

		const connect = () => {
			ws = new WebSocket(viewerChatSocketURL(sessionId, token));
			wsRef.current = ws;
			ws.onopen = () => {
				setStatus((s) => ({ ...s, connected: true, error: null }));
				// Catch-up: replay everything after the last rendered seq
				// (fromSeq 0 on first connect = the full transcript).
				ws?.send(JSON.stringify({ type: "sync", fromSeq: lastSeqRef.current }));
				pingTimer = setInterval(() => ws?.send(JSON.stringify({ type: "ping" })), PING_INTERVAL);
			};
			ws.onmessage = (ev) => {
				const frame = parseChatFrame(String(ev.data));
				if (!frame) return;
				if (frame.type === "session.state") {
					const version = frame.protocol_version ?? CHAT_PROTOCOL_VERSION;
					if (version > CHAT_PROTOCOL_VERSION) {
						setStatus((s) => ({
							...s,
							error: `session speaks protocol v${version}; this dashboard understands v${CHAT_PROTOCOL_VERSION}`,
						}));
					}
					setStatus((s) => ({
						...s,
						status: frame.status,
						turnState: (frame.turnState as TurnState) ?? s.turnState,
						model: frame.model ?? s.model,
						protocolVersion: version,
					}));
					return;
				}
				if (frame.type === "error") {
					setStatus((s) => ({ ...s, error: frame.message }));
					return;
				}
				if (frame.type === "message.completed" && frame.seq > lastSeqRef.current) {
					lastSeqRef.current = frame.seq;
				}
				setReduced((prev) => reduceFrame(prev, frame));
			};
			ws.onclose = () => {
				if (closed) return;
				setStatus((s) => ({ ...s, connected: false, status: "reconnecting" }));
				if (pingTimer) clearInterval(pingTimer);
				const delay = Math.min(RECONNECT_MAX, 1000 * 2 ** retryRef.current++);
				reconnectTimer = setTimeout(connect, delay);
			};
			ws.onerror = () => ws?.close();
		};

		connect();
		return () => {
			closed = true;
			if (pingTimer) clearInterval(pingTimer);
			if (reconnectTimer) clearTimeout(reconnectTimer);
			ws?.close();
			wsRef.current = null;
			retryRef.current = 0;
		};
	}, [sessionId, attempt]);

	return useMemo(
		() => ({ state: reduced, status, send, retry }),
		[reduced, status, send, retry],
	);
}
