// SessionChatPage component tests (§7.5 tier-2 viewer chat): the
// transcript reducer (completed authoritative, deltas advisory, tool
// chips) and the live pane against a mocked WebSocket implementing the
// §7.3 viewer relay frames.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, cleanup, waitFor, fireEvent, act } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { SessionChatPage } from "./SessionChatPage";
import { reduceFrame } from "../useTier2Chat";
import type { ChatFrame } from "../api";

beforeEach(() => {
	localStorage.setItem("solti.access_token", "test-token");
});

afterEach(() => {
	cleanup();
	vi.restoreAllMocks();
	localStorage.clear();
});

// --- reducer (pure) ---

describe("chat reducer", () => {
	const empty = { entries: [], streaming: null, toolChips: [] };

	it("persists completed records as the transcript keyed by seq", () => {
		const user: ChatFrame = {
			type: "message.completed",
			seq: 1,
			role: "user",
			content: { blocks: [{ type: "text", text: "hi" }] },
			usage: null,
		};
		const assistant: ChatFrame = {
			type: "message.completed",
			seq: 2,
			role: "assistant",
			content: { blocks: [{ type: "text", text: "hello" }] },
			usage: { input: 3, output: 4, totalTokens: 7, provenance: "measured" },
		};
		let s = reduceFrame(empty, user);
		s = reduceFrame(s, assistant);
		// A replay overlapping live delivery must not duplicate.
		s = reduceFrame(s, assistant);
		expect(s.entries.map((e) => e.seq)).toEqual([1, 2]);
		expect(s.entries[1].usage?.totalTokens).toBe(7);
		expect(s.streaming).toBeNull();
	});

	it("accumulates advisory deltas and clears the bubble on completed", () => {
		let s = reduceFrame(empty, { type: "message.delta", seq: 3, delta: "wor" });
		s = reduceFrame(s, { type: "message.delta", seq: 3, delta: "king" });
		expect(s.streaming?.text).toBe("working");
		s = reduceFrame(s, {
			type: "message.completed",
			seq: 3,
			role: "assistant",
			content: { blocks: [{ type: "text", text: "working now" }] },
			usage: null,
		});
		expect(s.streaming).toBeNull();
		expect(s.entries[0].blocks[0].type === "text" && s.entries[0].blocks[0].text).toBe("working now");
	});

	it("tool chips: start shows the chip, end removes it", () => {
		let s = reduceFrame(empty, {
			type: "tool.update",
			seq: 3,
			tool: "bash",
			phase: "start",
			summary: "pytest -q",
		});
		expect(s.toolChips).toEqual([{ tool: "bash", phase: "start", summary: "pytest -q" }]);
		s = reduceFrame(s, { type: "tool.update", seq: 3, tool: "bash", phase: "end", summary: "3 passed" });
		expect(s.toolChips).toEqual([]);
	});
});

// --- live pane against a fake WebSocket ---

class FakeWebSocket {
	static instances: FakeWebSocket[] = [];
	static last(): FakeWebSocket {
		return FakeWebSocket.instances[FakeWebSocket.instances.length - 1];
	}
	url: string;
	onopen: (() => void) | null = null;
	onmessage: ((ev: { data: string }) => void) | null = null;
	onclose: (() => void) | null = null;
	onerror: (() => void) | null = null;
	sent: string[] = [];
	constructor(url: string) {
		this.url = url;
		FakeWebSocket.instances.push(this);
	}
	send(data: string) {
		this.sent.push(data);
	}
	close() {}
	server(frame: unknown) {
		this.onmessage?.({ data: JSON.stringify(frame) });
	}
}

function renderChatPage() {
	return render(
		<MemoryRouter initialEntries={["/org/o/project/p/sessions/sess-9"]}>
			<Routes>
				<Route path="/org/:orgId/project/:projectId/sessions/:sessionId" element={<SessionChatPage />} />
			</Routes>
		</MemoryRouter>,
	);
}

describe("SessionChatPage", () => {
	it("connects to the viewer relay with session + token, syncs from 0, renders the replay", async () => {
		vi.stubGlobal("WebSocket", FakeWebSocket as unknown as typeof WebSocket);
		renderChatPage();
		const ws = await waitFor(() => {
			const sock = FakeWebSocket.last();
			expect(sock.url).toContain("/view?session=sess-9&token=test-token");
			return sock;
		});
		act(() => ws.onopen?.());
		expect(ws.sent[0]).toBe(JSON.stringify({ type: "sync", fromSeq: 0 }));
		act(() => {
			ws.server({ type: "session.state", status: "ready", turnState: "idle", model: "m", protocol_version: 2, chat_format_version: 2 });
			ws.server({ type: "message.completed", seq: 1, role: "user", content: { blocks: [{ type: "text", text: "fix the test" }] }, usage: null });
			ws.server({
				type: "message.completed",
				seq: 2,
				role: "assistant",
				content: { blocks: [{ type: "text", text: "done — suite green" }] },
				usage: { input: 10, output: 5, totalTokens: 15, provenance: "measured" },
			});
		});
		expect(screen.getByTestId("chat-log").textContent).toContain("fix the test");
		expect(screen.getByTestId("chat-log").textContent).toContain("done — suite green");
		expect(screen.getByTestId("chat-log").textContent).toContain("15 tokens (measured)");
		expect(screen.getByText("protocol v2")).toBeTruthy();
		expect(screen.getByText("idle — you can chat")).toBeTruthy();
	});

	it("streams deltas live into the streaming bubble and replaces on completed", async () => {
		vi.stubGlobal("WebSocket", FakeWebSocket as unknown as typeof WebSocket);
		renderChatPage();
		const ws = FakeWebSocket.last();
		act(() => ws.onopen?.());
		act(() => {
			ws.server({ type: "session.state", status: "ready", turnState: "turn_running", protocol_version: 2 });
			ws.server({ type: "message.delta", seq: 3, delta: "wor" });
			ws.server({ type: "message.delta", seq: 3, delta: "king…" });
		});
		expect(screen.getByTestId("chat-log").textContent).toContain("working…");
		expect(screen.getByTestId("chat-log").querySelector(".chat-streaming")).toBeTruthy();
		act(() => {
			ws.server({
				type: "message.completed",
				seq: 3,
				role: "assistant",
				content: { blocks: [{ type: "text", text: "working. done." }] },
				usage: null,
			});
		});
		expect(screen.getByTestId("chat-log").textContent).toContain("working. done.");
		expect(screen.getByTestId("chat-log").querySelector(".chat-streaming")).toBeNull();
	});

	it("shows tool chips while running and sends composer input over the socket", async () => {
		vi.stubGlobal("WebSocket", FakeWebSocket as unknown as typeof WebSocket);
		renderChatPage();
		const ws = FakeWebSocket.last();
		act(() => ws.onopen?.());
		act(() => {
			ws.server({ type: "session.state", status: "running", turnState: "turn_running", protocol_version: 2 });
			ws.server({ type: "tool.update", seq: 3, tool: "bash", phase: "start", summary: "pytest -q" });
		});
		const chip = screen.getByText(/bash/);
		expect(chip).toBeTruthy();
		fireEvent.change(screen.getByLabelText("Message"), { target: { value: "now check the logs" } });
		fireEvent.click(screen.getByRole("button", { name: "Send" }));
		expect(ws.sent.some((m) => m === JSON.stringify({ type: "send", text: "now check the logs" }))).toBe(true);
		act(() => ws.server({ type: "tool.update", seq: 3, tool: "bash", phase: "end" }));
		await waitFor(() => expect(screen.queryByText(/bash/)).toBeNull());
	});

	it("reconnects and re-syncs from the last seen seq", async () => {
		vi.useFakeTimers();
		try {
			vi.stubGlobal("WebSocket", FakeWebSocket as unknown as typeof WebSocket);
			renderChatPage();
			const first = FakeWebSocket.last();
			act(() => first.onopen?.());
			act(() => {
				first.server({ type: "session.state", status: "ready", turnState: "idle", protocol_version: 2 });
				first.server({ type: "message.completed", seq: 5, role: "user", content: { blocks: [{ type: "text", text: "x" }] }, usage: null });
			});
			act(() => first.onclose?.());
			expect(screen.getByText("reconnecting")).toBeTruthy();
			await act(async () => {
				await vi.advanceTimersByTimeAsync(1100);
			});
			const second = FakeWebSocket.last();
			expect(second).not.toBe(first);
			act(() => second.onopen?.());
			expect(second.sent[0]).toBe(JSON.stringify({ type: "sync", fromSeq: 5 }));
		} finally {
			vi.useRealTimers();
		}
	});
});
