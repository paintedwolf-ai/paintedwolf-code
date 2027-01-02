import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AgentSessionPresence, SourceChange, SourceWalkResponse } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { AGENT_LINGER_MS } from "../components/agent-presence.ts";
import {
  noteReviewChangeStats,
  noteReviewLanding,
  projectLiveRows,
  resetReviewLiveForTests,
  reviewLiveSnapshot,
  syncReviewPresence,
} from "./review-live.ts";
import { liveRowsInScope, reviewRowKey } from "./review-model.ts";
import { resetFilesStagePaneForTests } from "./review-pane.ts";
import { resetScopeResolutionForTests, resolveScope } from "../tree/scope-resolution.ts";

const PROJECT = "p1";

function chat(sessionId: string, over: Partial<AgentSessionPresence> = {}): AgentSessionPresence {
  return { session_id: sessionId, title: `Chat ${sessionId}`, turn: 3, activities: [], reads: [], intents: [], worker_drafts: [], ...over };
}

function sessions(...chats: AgentSessionPresence[]): Map<string, AgentSessionPresence> {
  return new Map(chats.map((c) => [c.session_id, c]));
}

function editing(sessionId: string, path: string, toolCallId: string): AgentSessionPresence {
  return chat(sessionId, {
    intents: [{ id: `i-${toolCallId}`, tool_call_id: toolCallId, tool: "edit", operation: "edit", state: "pending",
      root_id: "r1", path, extent: "range", ranges: [{ start_line: 1, end_line: 1 }] }],
  });
}

function landing(path: string, over: Partial<SourceChange> = {}): SourceChange {
  return { root_id: "r1", path, op: "write", origin: "agent", ts: "2026-09-18T00:00:00Z", ...over } as SourceChange;
}

function paths(): string[] {
  return reviewLiveSnapshot(PROJECT).rows.map((row) => `${row.path}:${row.state}${row.phase === "past" ? ":past" : ""}`);
}

/** One comparison answer; its claim is newer than every landing noted before it started. */
function answer() {
  let release!: () => void;
  const gate = new Promise<void>((resolve) => { release = resolve; });
  const client = stubClient({
    listProjectSourceWalk: vi.fn(async (): Promise<SourceWalkResponse> => {
      await gate;
      return { baseline: "presentation", files: [], git_changes: [], commands: [], turns: [], commit_available: false, next_cursor: undefined };
    }),
    listProjectSourceSeen: vi.fn(async () => ({ files: [], next_cursor: undefined })),
  });
  const flight = resolveScope(PROJECT, client, null);
  return { land: async () => { release(); await flight; } };
}

describe("projectLiveRows", () => {
  it("lists what agents are about to change, never what they read", () => {
    const rows = projectLiveRows(sessions(chat("s1", {
      activities: [
        { tool_call_id: "r", tool: "read", root_id: "r1", path: "read.ts", kind: "reading" },
        { tool_call_id: "g", tool: "grep", root_id: "r1", path: "src", kind: "reading" },
        { tool_call_id: "w", tool: "write", root_id: "r1", path: "write.ts", kind: "editing" },
      ],
      reads: [{ id: "x", tool_call_id: "r", tool: "read", root_id: "r1", path: "read.ts", extent: "whole_file", ranges: [], sequence: 1, stale: false } as never],
    })));
    expect([...rows.values()].map((row) => row.path)).toEqual(["write.ts"]);
  });

  it("keeps per-session/turn rows in projectLiveRows and aggregates strongest state in shared scope", () => {
    const rows = projectLiveRows(sessions(
      chat("s1", {
        worker_drafts: [{ worker_id: "j1", state: "ready", root_id: "r1", path: "a.ts", extent: "whole_file", ranges: [] }],
      }),
      chat("s2", {
        turn: 7,
        intents: [{ id: "i", tool_call_id: "c2", tool: "edit", operation: "edit", state: "awaiting_approval",
          root_id: "r1", path: "a.ts", extent: "range", ranges: [] }],
      }),
    ));
    expect(rows.size).toBe(2);
    const shared = liveRowsInScope([...rows.values()], {
      scope: { kind: "commit" },
      subject: null,
      turn: null,
      comparisonOff: false,
    });
    expect(shared).toEqual([{
      rootId: "r1", path: "a.ts", state: "waiting", chatId: "s2", chatTitle: "Chat s2", turn: 7,
      toolCallIds: ["c2"], jobIds: ["j1"],
    }]);
  });

  it("names worker draft states the way Review reads them", () => {
    const rows = projectLiveRows(sessions(chat("s1", {
      worker_drafts: (["reserved", "drafting", "ready", "landing"] as const).map((state) => ({
        worker_id: "j", state, root_id: "r1", path: `${state}.ts`, extent: "whole_file" as const, ranges: [],
      })),
    })));
    expect([...rows.values()].map((row) => row.state)).toEqual(["reserved", "sandbox", "ready", "landing"]);
  });
});

describe("review live rows", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetReviewLiveForTests();
    resetScopeResolutionForTests();
    resetFilesStagePaneForTests();
  });
  afterEach(() => {
    resetReviewLiveForTests();
    vi.useRealTimers();
  });

  it("holds a landed edit until an answer read after the landing arrives", async () => {
    syncReviewPresence(PROJECT, sessions(editing("s1", "a.ts", "c1")));
    expect(paths()).toEqual(["a.ts:editing"]);

    // A read already in flight when the file lands may not include it.
    const inFlight = answer();
    noteReviewLanding(PROJECT, landing("a.ts", { session_id: "s1", tool_call_id: "c1" }));
    syncReviewPresence(PROJECT, sessions());
    vi.advanceTimersByTime(AGENT_LINGER_MS * 4);
    expect(paths()).toEqual(["a.ts:landing"]);

    await inFlight.land();
    expect(paths()).toEqual(["a.ts:landing"]);

    await answer().land();
    vi.advanceTimersByTime(AGENT_LINGER_MS);
    expect(paths()).toEqual([]);
  });

  it("holds a landing that arrives just after its presence ended", async () => {
    syncReviewPresence(PROJECT, sessions(editing("s1", "a.ts", "c1")));
    syncReviewPresence(PROJECT, sessions());
    noteReviewLanding(PROJECT, landing("a.ts", { session_id: "s1", tool_call_id: "c1" }));
    vi.advanceTimersByTime(AGENT_LINGER_MS * 4);
    expect(paths()).toEqual(["a.ts:landing"]);
    await answer().land();
    vi.advanceTimersByTime(AGENT_LINGER_MS);
    expect(paths()).toEqual([]);
  });

  it("shows editing that never landed as past for the linger time, then drops it", () => {
    syncReviewPresence(PROJECT, sessions(editing("s1", "a.ts", "c1")));
    vi.advanceTimersByTime(60_000);
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual(["a.ts:editing:past"]);
    vi.advanceTimersByTime(AGENT_LINGER_MS - 1);
    expect(paths()).toEqual(["a.ts:editing:past"]);
    vi.advanceTimersByTime(1);
    expect(paths()).toEqual([]);
  });

  it("drops a state that asks for action as soon as it ends", () => {
    syncReviewPresence(PROJECT, sessions(chat("s1", {
      intents: [{ id: "i", tool_call_id: "c1", tool: "edit", operation: "edit", state: "awaiting_approval",
        root_id: "r1", path: "a.ts", extent: "range", ranges: [] }],
    })));
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual([]);
  });

  it("never shows a released landing as past", async () => {
    syncReviewPresence(PROJECT, sessions(editing("s1", "a.ts", "c1")));
    noteReviewLanding(PROJECT, landing("a.ts", { session_id: "s1", tool_call_id: "c1" }));
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual(["a.ts:landing"]);
    await answer().land();
    expect(paths()).toEqual([]);
  });

  it("hands a worker's drafts to its promotion by job", async () => {
    syncReviewPresence(PROJECT, sessions(chat("s1", {
      worker_drafts: [{ worker_id: "j1", state: "landing", root_id: "r1", path: "w.ts", extent: "whole_file", ranges: [] }],
    })));
    noteReviewLanding(PROJECT, landing("w.ts", { session_id: "s1", worker_id: "j1", tool_call_id: "promote-1" }));
    syncReviewPresence(PROJECT, sessions());
    vi.advanceTimersByTime(AGENT_LINGER_MS * 4);
    expect(paths()).toEqual(["w.ts:landing"]);
    await answer().land();
    vi.advanceTimersByTime(AGENT_LINGER_MS);
    expect(paths()).toEqual([]);
  });

  it("does not take someone else's write to the same file as the row's landing", () => {
    syncReviewPresence(PROJECT, sessions(editing("s1", "a.ts", "c1")));
    noteReviewLanding(PROJECT, landing("a.ts", { origin: "user", session_id: "s1" }));
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual(["a.ts:editing:past"]);
    vi.advanceTimersByTime(AGENT_LINGER_MS);
    expect(paths()).toEqual([]);
  });

  it("attaches line counts to a file's newest landing once", () => {
    noteReviewLanding(PROJECT, landing("a.ts"));
    noteReviewChangeStats(PROJECT, "r1", "a.ts", { added: 3, removed: 1 });
    noteReviewChangeStats(PROJECT, "r1", "a.ts", { added: 9, removed: 9 });
    expect(reviewLiveSnapshot(PROJECT).stats.get(reviewRowKey("r1", "a.ts"))).toEqual({ added: 3, removed: 1 });
    noteReviewLanding(PROJECT, landing("a.ts"));
    expect(reviewLiveSnapshot(PROJECT).stats.has(reviewRowKey("r1", "a.ts"))).toBe(false);
  });

  it("keeps concurrent same-path writers separate across sessions, lands only the matching operation, and aggregates in shared scope", () => {
    syncReviewPresence(PROJECT, sessions(
      chat("s1", {
        turn: 2,
        intents: [{ id: "i1", tool_call_id: "c1", tool: "edit", operation: "edit", state: "awaiting_approval",
          root_id: "r1", path: "shared.ts", extent: "range", ranges: [] }],
      }),
      chat("s2", {
        turn: 4,
        activities: [{ tool_call_id: "c2", tool: "write", root_id: "r1", path: "shared.ts", kind: "editing" }],
      }),
    ));

    const snapshot = reviewLiveSnapshot(PROJECT).rows;
    // Session-scoped s2 sees its own live row even though s1 has a higher-rank waiting state on shared.ts.
    const s2Rows = liveRowsInScope(snapshot, {
      scope: { kind: "session" },
      subject: { sessionId: "s2", title: "Chat s2", sessionScoped: true },
      turn: null,
      comparisonOff: false,
    });
    expect(s2Rows).toHaveLength(1);
    expect(s2Rows[0]).toMatchObject({ path: "shared.ts", chatId: "s2", state: "editing" });

    // Session-scoped views isolate s1 and s2 to their own live rows on shared.ts.
    const s1SessionRows = liveRowsInScope(snapshot, {
      scope: { kind: "session" },
      subject: { sessionId: "s1", title: "Chat s1", sessionScoped: true },
      turn: null,
      comparisonOff: false,
    });
    const s2SessionRows = liveRowsInScope(snapshot, {
      scope: { kind: "session" },
      subject: { sessionId: "s2", title: "Chat s2", sessionScoped: true },
      turn: null,
      comparisonOff: false,
    });
    expect(s1SessionRows).toHaveLength(1);
    expect(s1SessionRows[0]).toMatchObject({ path: "shared.ts", chatId: "s1", state: "waiting" });
    expect(s2SessionRows).toHaveLength(1);
    expect(s2SessionRows[0]).toMatchObject({ path: "shared.ts", chatId: "s2", state: "editing" });

    // Shared-checkout commit view (sessionScoped: false) aggregates into one strongest row.
    const sharedCommitRows = liveRowsInScope(snapshot, {
      scope: { kind: "commit" },
      subject: { sessionId: "s2", title: "Chat s2", sessionScoped: false },
      turn: null,
      comparisonOff: false,
    });
    expect(sharedCommitRows).toHaveLength(1);
    expect(sharedCommitRows[0]).toMatchObject({ path: "shared.ts", chatId: "s1", state: "waiting" });

    // Landing s2's c2 transitions ONLY s2 to landing; s1 remains waiting.
    noteReviewLanding(PROJECT, landing("shared.ts", { session_id: "s2", tool_call_id: "c2" }));
    syncReviewPresence(PROJECT, sessions(
      chat("s1", {
        turn: 2,
        intents: [{ id: "i1", tool_call_id: "c1", tool: "edit", operation: "edit", state: "awaiting_approval",
          root_id: "r1", path: "shared.ts", extent: "range", ranges: [] }],
      }),
    ));
    const afterLanding = reviewLiveSnapshot(PROJECT).rows;
    const s1After = liveRowsInScope(afterLanding, {
      scope: { kind: "session" },
      subject: { sessionId: "s1", title: "Chat s1", sessionScoped: true },
      turn: null,
      comparisonOff: false,
    });
    const s2After = liveRowsInScope(afterLanding, {
      scope: { kind: "session" },
      subject: { sessionId: "s2", title: "Chat s2", sessionScoped: true },
      turn: null,
      comparisonOff: false,
    });
    expect(s1After).toHaveLength(1);
    expect(s1After[0]!.state).toBe("waiting");
    expect(s2After).toHaveLength(1);
    expect(s2After[0]!.state).toBe("landing");
  });

  it("matches landings by call or turn when known and falls back to chat only when neither is known", () => {
    // Same chat s1 has turn-2 waiting work (c1) and turn-3 editing work (c2) on the same file.
    syncReviewPresence(PROJECT, sessions(
      chat("s1", {
        turn: 2,
        intents: [{ id: "i1", tool_call_id: "c1", tool: "edit", operation: "edit", state: "awaiting_approval",
          root_id: "r1", path: "same.ts", extent: "range", ranges: [] }],
      }),
    ));
    // Landing with a different known tool_call_id must NOT mark c1's row as landing.
    noteReviewLanding(PROJECT, landing("same.ts", { session_id: "s1", tool_call_id: "c-other", turn: 2 }));
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual([]);

    // Now test turn discrimination when tool_call_id/worker_id are absent.
    syncReviewPresence(PROJECT, sessions(
      chat("s1", {
        turn: 3,
        intents: [{ id: "i2", tool_call_id: "c2", tool: "edit", operation: "edit", state: "awaiting_approval",
          root_id: "r1", path: "same.ts", extent: "range", ranges: [] }],
      }),
    ));
    // Landing from turn 2 on the same chat must NOT mark turn 3's row as landing.
    noteReviewLanding(PROJECT, landing("same.ts", { session_id: "s1", turn: 2 }));
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual([]);

    // Landing from the matching turn (with no call/job) DOES mark turn 3's row as landing.
    syncReviewPresence(PROJECT, sessions(
      chat("s1", {
        turn: 3,
        intents: [{ id: "i2", tool_call_id: "c2", tool: "edit", operation: "edit", state: "awaiting_approval",
          root_id: "r1", path: "same.ts", extent: "range", ranges: [] }],
      }),
    ));
    noteReviewLanding(PROJECT, landing("same.ts", { session_id: "s1", turn: 3 }));
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual(["same.ts:landing"]);

    // Control: landing with only session_id (no call, job, or turn) falls back to matching the chat.
    resetReviewLiveForTests();
    syncReviewPresence(PROJECT, sessions(
      chat("s1", {
        turn: 4,
        intents: [{ id: "i3", tool_call_id: "c3", tool: "edit", operation: "edit", state: "awaiting_approval",
          root_id: "r1", path: "fallback.ts", extent: "range", ranges: [] }],
      }),
    ));
    noteReviewLanding(PROJECT, landing("fallback.ts", { session_id: "s1" }));
    syncReviewPresence(PROJECT, sessions());
    expect(paths()).toEqual(["fallback.ts:landing"]);
  });
});
