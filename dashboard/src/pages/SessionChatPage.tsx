// SessionChatPage — the tier-2 interactive session view (§7.5 tier 2):
// the transcript rendered from chat.jsonl v2 blocks as relayed by the
// §7.5 chat records, live deltas (advisory), tool.update chips, a
// message composer, and reconnect-with-sync (the hook owns the §7.3
// viewer socket). Sessions that are not tier-2 interactive still render
// whatever the relay delivers (tier 0/1 stdout lines are not chat
// records — the pane then stays read-only with live status).

import { useMemo, useRef, useState } from "react";
import { useParams } from "react-router-dom";
import { useTier2Chat, type TranscriptEntry } from "../useTier2Chat";

function BlockView({ block }: { block: TranscriptEntry["blocks"][number] }) {
	if (block.type === "text") {
		return <p className="chat-text">{block.text}</p>;
	}
	if (block.type === "image") {
		return (
			<a className="chat-attachment" href={`/v1/objects/${encodeURIComponent(block.ref)}`} target="_blank" rel="noreferrer">
				image ({block.mime ?? "binary"}) — {block.ref}
			</a>
		);
	}
	return (
		<a className="chat-attachment" href={`/v1/objects/${encodeURIComponent(block.ref)}`} target="_blank" rel="noreferrer">
			file {block.name ? `“${block.name}”` : ""} — {block.ref}
		</a>
	);
}

function UsageView({ usage }: { usage: TranscriptEntry["usage"] }) {
	if (!usage) return null;
	return (
		<span className="chat-usage" data-provenance={usage.provenance}>
			{usage.totalTokens} tokens ({usage.provenance})
			{usage.cost?.total ? ` · $${usage.cost.total.toFixed(4)}` : ""}
		</span>
	);
}

export function SessionChatPage() {
	const { sessionId } = useParams<{ sessionId: string }>();
	const { state, status, send, retry } = useTier2Chat(sessionId);
	const [draft, setDraft] = useState("");
	const logRef = useRef<HTMLDivElement>(null);

	const turnLabel = useMemo(() => {
		if (!status.connected) return status.status;
		if (status.turnState === "turn_running") return "working…";
		return "idle — you can chat";
	}, [status.connected, status.status, status.turnState]);

	function submit(e: React.FormEvent) {
		e.preventDefault();
		const text = draft.trim();
		if (!text) return;
		send(text);
		setDraft("");
	}

	return (
		<main className="session-chat-page">
			<h2>Session {sessionId}</h2>
			<div className="chat-status" data-connected={status.connected ? "true" : "false"}>
				<span className="chat-turn">{turnLabel}</span>
				{status.model && <span className="chat-model">{status.model}</span>}
				{status.protocolVersion !== null && (
					<span className="chat-protocol">protocol v{status.protocolVersion}</span>
				)}
				{!status.connected && (
					<button className="chat-retry" onClick={retry}>
						Reconnect
					</button>
				)}
			</div>
			{status.error && <div className="error">{status.error}</div>}
			{state.toolChips.length > 0 && (
				<div className="chat-tools">
					{state.toolChips.map((chip) => (
						<span key={chip.tool} className={`chat-tool-chip chat-tool-${chip.phase}`} data-tool={chip.tool}>
							{chip.tool}
							{chip.phase === "start" ? " ↻" : " ·"}
							{chip.summary ? ` ${chip.summary}` : ""}
						</span>
					))}
				</div>
			)}
			<div className="chat-log" ref={logRef} data-testid="chat-log">
				{state.entries.length === 0 && !state.streaming && (
					<p className="chat-empty">
						No transcript yet. Interactive (tier 2) sessions show the full chat here; while a run is live
						the replay arrives over the viewer relay.
					</p>
				)}
				{state.entries.map((entry) => (
					<div key={entry.seq} className={`chat-message chat-${entry.role}`} data-seq={entry.seq}>
						<div className="chat-role">{entry.role}</div>
						<div className="chat-body">
							{entry.blocks.map((block, i) => (
								<BlockView key={i} block={block} />
							))}
							<UsageView usage={entry.usage} />
						</div>
					</div>
				))}
				{state.streaming && (
					<div className="chat-message chat-assistant chat-streaming" data-seq={state.streaming.seq}>
						<div className="chat-role">assistant</div>
						<div className="chat-body">
							<p className="chat-text">{state.streaming.text}</p>
						</div>
					</div>
				)}
			</div>
			<form className="chat-composer" onSubmit={submit}>
				<input
					value={draft}
					onChange={(e) => setDraft(e.target.value)}
					placeholder="Message the agent…"
					disabled={status.turnState === "unknown" && !status.connected}
					aria-label="Message"
				/>
				<button type="submit" disabled={!draft.trim()}>
					Send
				</button>
			</form>
		</main>
	);
}
