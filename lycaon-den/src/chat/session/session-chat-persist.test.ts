// @vitest-environment jsdom
import { createStore } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  captureSessionChatFromStore,
  clearSessionChatCacheForTests,
  getSessionChatCache,
  putSessionChatCache,
} from "./session-chat-cache.ts";
import {
  parsePersistedSessionSnapshot,
  persistedSnapshotMatchesRevision,
  seedSessionChatCacheFromPersisted,
  syncCachedProjectsToDisk,
  toSessionChatSnapshot,
  trimSnapshotForPersist,
} from "./session-chat-persist.ts";
import { EMPTY_APP_STATE_V1 } from "../../../shared/app-state-types.ts";
import type { SessionChatSnapshot } from "./session-chat-snapshot.ts";
import {
  getAppStateSnapshot,
  resetAppStateSnapshotForTests,
  setAppStateSnapshot,
} from "../../store/app-state-snapshot.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import {
  DEFAULT_TRANSCRIPT_PAGE_LIMIT,
  TRANSCRIPT_RESIDENT_ORD_BUDGET,
  TRANSCRIPT_TAIL_BUDGET,
  residentPageOrds,
} from "../transcript/layout/transcript-window.ts";

vi.mock("../../platform/connection/health.ts", () => ({
  lastSeenStoreRevision: () => 7,
}));

function sampleSnapshot(): SessionChatSnapshot {
  const messages = [{ id: "m1", role: "user" as const, origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "hi", seq: 1, created_at: "t" }];
  return {
    scope: { projectId: "p1", sessionId: "s1" },
    touchedAt: 1,
    session: {
      mode: "agent" as const,
      started: true,
      root_session_id: "s1",
      id: "s1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "p1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    },
    transcript: {
      tail: messages,
      pages: {},
      hasTailGap: false,
      hasMoreBefore: false,
      hasMoreAfter: false,
    },
    messages,
    transcriptWatermark: 1,
    turnClocks: [],
    turnLoads: [],
    workers: [],
    workerTranscripts: {},
    workflowRuns: [],
    workflowCatalog: [],
    blueprints: [],
    pendingCheckpoints: [],
  };
}

describe("session-chat-persist", () => {
  beforeEach(() => {
    resetAppStateSnapshotForTests();
  });

  it("captures pending store data without sharing its transcript, workers, or turn clocks", () => {
    const sample = sampleSnapshot();
    const [state, setState] = createStore<Parameters<typeof captureSessionChatFromStore>[0]["state"]>({
      currentSession: sample.session,
      transcriptSessionId: sample.scope.sessionId,
      transcript: sample.transcript,
      transcriptWatermark: sample.transcriptWatermark,
      workers: [{
        id: "worker",
        parent_session_id: sample.scope.sessionId,
        label: "implementer",
        agent_type: "implementer",
        status: "running",
        created_at: "t",
      }],
      workerTranscripts: {},
      turnClocks: {
        m1: { session_id: sample.scope.sessionId, active_ms: 10, work_ms: 5, running: false },
      },
      turnLoads: {},
      workflowRuns: [],
      workflowCatalog: [],
      blueprints: [],
      pendingCheckpoints: [],
    });
    const before = captureSessionChatFromStore({ state }, sample.scope);
    setState(draft => {
      draft.transcript.tail[0]!.content = "new text";
      draft.workers[0]!.status = "complete";
      draft.turnClocks.m1!.active_ms = 20;
    });
    const after = captureSessionChatFromStore({ state }, sample.scope);

    expect(after?.messages[0]?.content).toBe("new text");
    expect(after?.workers[0]?.status).toBe("complete");
    expect(after?.turnClocks[0]?.active_ms).toBe(20);
    expect(before?.messages[0]?.content).toBe("hi");
    expect(before?.workers[0]?.status).toBe("running");
    expect(before?.turnClocks[0]?.active_ms).toBe(10);
  });

  it("caps older pages to the resident message budget and stamps store revision", () => {
    const pages: Record<
      string,
      {
        id: string;
        role: "user";
        origin: "user";
        authority: "user";
        trust_tier: "trusted";
        content: string;
        seq: number;
        created_at: string;
        ord: number;
      }[]
    > = {};
    const pageCount = TRANSCRIPT_RESIDENT_ORD_BUDGET / DEFAULT_TRANSCRIPT_PAGE_LIMIT + 3;
    for (let i = 0; i < pageCount; i++) {
      const start = i * DEFAULT_TRANSCRIPT_PAGE_LIMIT + 1;
      const end = start + DEFAULT_TRANSCRIPT_PAGE_LIMIT - 1;
      pages[`${start}:${end}`] = Array.from(
        { length: DEFAULT_TRANSCRIPT_PAGE_LIMIT },
        (_, j) => {
          const ord = start + j;
          return {
            id: `p${ord}`,
            role: "user" as const,
            origin: "user" as const,
            authority: "user" as const,
            trust_tier: "trusted" as const,
            content: `page ${ord}`,
            seq: ord,
            created_at: "t",
            ord,
          };
        },
      );
    }
    const base = sampleSnapshot();
    const persisted = trimSnapshotForPersist({
      ...base,
      transcript: {
        tail: base.transcript.tail,
        pages,
        hasTailGap: false,
        hasMoreBefore: true,
        hasMoreAfter: false,
      },
    });
    expect(residentPageOrds(persisted.transcript.pages)).toBeLessThanOrEqual(
      TRANSCRIPT_RESIDENT_ORD_BUDGET,
    );
    expect(persisted.transcript.hasTailGap).toBe(true);
    expect(persisted.storeRevisionAtPersist).toBe(7);
    expect(persisted).not.toHaveProperty("workerTranscripts");
  });

  it("rejects snapshots that lack the canonical transcript window", () => {
    expect(
      parsePersistedSessionSnapshot({
        ...trimSnapshotForPersist(sampleSnapshot()),
        transcript: undefined,
      }),
    ).toBeNull();
  });

  it("ignores malformed cached queues and retains valid ones", () => {
    const persisted = trimSnapshotForPersist(sampleSnapshot());
    const queue = { revision: 2, queue_items: [{ id: "q1", submitted_by: "person", text: "queued", created_at: "t" }], hold: false, sending: false };
    expect(parsePersistedSessionSnapshot({ ...persisted, queueDraft: queue })?.queueDraft).toEqual(queue);
    for (const queueDraft of [{}, { ...queue, revision: NaN }, { ...queue, queue_items: [{}] }]) {
      expect(parsePersistedSessionSnapshot({ ...persisted, queueDraft })?.queueDraft).toBeUndefined();
    }
  });

  it("parses persisted snapshots and matches revision", () => {
    const persisted = trimSnapshotForPersist(sampleSnapshot());
    expect(parsePersistedSessionSnapshot(persisted)?.scope.sessionId).toBe("s1");
    setAppStateSnapshot({
      version: 1,
      recents: [],
      lastSessionSnapshot: persisted,
    });
    expect(persistedSnapshotMatchesRevision(7)).toBe(true);
    expect(persistedSnapshotMatchesRevision(8)).toBe(false);
  });

  it("accepts an explicit unknown revision only while the sidecar revision is unknown", () => {
    const persisted = {
      ...trimSnapshotForPersist(sampleSnapshot()),
      storeRevisionAtPersist: null,
    };
    setAppStateSnapshot({
      version: 1,
      recents: [],
      lastSessionSnapshot: persisted,
    });
    expect(persistedSnapshotMatchesRevision(null)).toBe(true);
    expect(persistedSnapshotMatchesRevision(1)).toBe(false);
  });

  it("rehydrates a cached roster that predates host labels", () => {
    const persisted = trimSnapshotForPersist(sampleSnapshot());
    const row = { id: "w1", agent_type: "reviewer", status: "running", created_at: "t" };
    expect(parsePersistedSessionSnapshot({ ...persisted, workers: [row] })).toBeNull();
    const labeled = { ...row, label: "Review team" };
    expect(parsePersistedSessionSnapshot({ ...persisted, workers: [labeled] })?.workers).toEqual([labeled]);
  });

  it("rejects snapshots whose session names another project or session", () => {
    const persisted = trimSnapshotForPersist(sampleSnapshot());
    expect(parsePersistedSessionSnapshot(persisted)?.scope).toEqual(persisted.scope);
    for (const session of [
      { ...persisted.session, project_id: "p-other" },
      { ...persisted.session, id: "s-other" },
      { ...persisted.session, project_id: undefined },
      { ...persisted.session, project_id: null },
      { ...persisted.session, project_id: "" },
      { ...persisted.session, project_id: "   " },
      { ...persisted.session, project_id: 123 },
    ]) {
      expect(parsePersistedSessionSnapshot({ ...persisted, session })).toBeNull();
    }
  });

  it("returns null without throwing when persisted session.project_id is missing, null, non-string, or blank", () => {
    const persisted = trimSnapshotForPersist(sampleSnapshot());
    // Valid neighboring control parses normally.
    expect(parsePersistedSessionSnapshot(persisted)?.scope).toEqual({
      projectId: "p1",
      sessionId: "s1",
    });

    const { project_id: _omitted, ...withoutProjectId } = persisted.session;
    for (const session of [
      withoutProjectId,
      { ...persisted.session, project_id: null },
      { ...persisted.session, project_id: 123 },
      { ...persisted.session, project_id: { id: "p1" } },
      { ...persisted.session, project_id: "   " },
    ]) {
      expect(parsePersistedSessionSnapshot({ ...persisted, session })).toBeNull();
    }
  });

  it("rejects snapshots missing canonical persistence fields", () => {
    const persisted = trimSnapshotForPersist(sampleSnapshot());
    const { storeRevisionAtPersist: _, ...missingRevision } = persisted;
    expect(parsePersistedSessionSnapshot(missingRevision)).toBeNull();
    expect(
      parsePersistedSessionSnapshot({
        ...persisted,
        workflowRuns: undefined,
      }),
    ).toBeNull();
  });

  it("persists cached project summaries", async () => {
    await syncCachedProjectsToDisk([wireProject("/tmp/p", "p1")]);
    expect(getAppStateSnapshot().cachedProjects?.[0]?.id).toBe("p1");
  });
});

describe("persisted snapshot size", () => {
  const row = (id: string, seq: number) => ({
    id,
    seq,
    role: "assistant" as const,
    origin: "model" as const,
    authority: "system" as const,
    trust_tier: "trusted" as const,
    content: "x".repeat(64),
    created_at: "t",
  });

  const withTail = (tail: ReturnType<typeof row>[]): SessionChatSnapshot => ({
    ...sampleSnapshot(),
    transcript: {
      tail,
      pages: {},
      hasTailGap: false,
      hasMoreBefore: false,
      hasMoreAfter: false,
    },
    messages: tail,
  });

  it("bounds the tail and never writes the derivable message list", () => {
    const tail = Array.from({ length: TRANSCRIPT_TAIL_BUDGET + 50 }, (_, i) =>
      row(`m${i}`, i),
    );
    const persisted = trimSnapshotForPersist(withTail(tail));

    // Oversized snapshots obey the live tail budget.
    expect(persisted.transcript.tail).toHaveLength(TRANSCRIPT_TAIL_BUDGET);
    expect(persisted.transcript.tail[TRANSCRIPT_TAIL_BUDGET - 1]?.id).toBe(
      tail[tail.length - 1]?.id,
    );
    expect(persisted.transcript.hasMoreBefore).toBe(true);
    expect("messages" in persisted).toBe(false);
  });

  it("preserves contiguous live history through repeated persistence and restore", () => {
    const tail = Array.from({ length: 150 }, (_, index) => ({ ...row(`m${index}`, index + 2), ord: index + 2 }));
    let snapshot = withTail(tail);
    snapshot.transcript.pages = { "1:1": [{ ...row("older", 1), ord: 1 }] };
    for (let cycle = 0; cycle < 20; cycle++) {
      const persisted = trimSnapshotForPersist(snapshot);
      expect(persisted.transcript.hasTailGap).toBe(false);
      expect(persisted.transcript.tail).toHaveLength(150);
      snapshot = toSessionChatSnapshot(persisted);
      expect(snapshot.messages.at(-1)?.id).toBe("m149");
    }
  });

  it("records a gap when persistence trims a tail above retained pages", () => {
    const tail = Array.from(
      { length: TRANSCRIPT_TAIL_BUDGET + 1 },
      (_, index) => row(`m${index}`, index + 2),
    );
    const snapshot = withTail(tail);
    snapshot.transcript.pages = { "1:1": [{ ...row("older", 1), ord: 1 }] };

    expect(trimSnapshotForPersist(snapshot).transcript.hasTailGap).toBe(true);
  });

  it("restores the message list by deriving it from the window", () => {
    const tail = [row("a", 1), row("b", 2)];
    const persisted = trimSnapshotForPersist(withTail(tail));

    expect(toSessionChatSnapshot(persisted).messages.map((m) => m.id)).toEqual([
      "a",
      "b",
    ]);
  });

  it("rejects malformed transcript rows at parse boundary and allows normal loading recovery", () => {
    clearSessionChatCacheForTests();
    const valid = trimSnapshotForPersist(sampleSnapshot());

    const malformedCases = [
      {
        ...valid,
        transcript: { ...valid.transcript, tail: [null] },
      },
      {
        ...valid,
        transcript: { ...valid.transcript, pages: { "1:1": [null] } },
      },
      {
        ...valid,
        transcript: {
          ...valid.transcript,
          pages: { "1:2": [row("ok", 1), null] },
        },
      },
      {
        ...valid,
        transcript: {
          ...valid.transcript,
          tail: [{ ...row("bad-role", 1), role: "unknown" }],
        },
      },
      {
        ...valid,
        transcript: {
          ...valid.transcript,
          tail: [{ ...row("bad-kind", 1), kind: 123 }],
        },
      },
      ...[
        { content: "body", origin: "attachment", authority: "user", source: 5 },
        { content: "body", origin: "attachment", authority: "user", path: { rel: "a.ts" } },
        { origin: "attachment", authority: "user" },
      ].map((part) => ({
        ...valid,
        transcript: { ...valid.transcript, tail: [{ ...row("bad-part", 1), content_parts: [part] }] },
      })),
    ];
    const withPart = {
      ...valid,
      transcript: {
        ...valid.transcript,
        tail: [{ ...row("part", 1), content_parts: [{ content: "body", origin: "attachment", authority: "user", source: "notes.txt" }] }],
      },
    };
    expect(parsePersistedSessionSnapshot(withPart)).not.toBeNull();

    for (const raw of malformedCases) {
      expect(parsePersistedSessionSnapshot(raw)).toBeNull();
      setAppStateSnapshot({
        ...EMPTY_APP_STATE_V1,
        lastActiveProjectId: "p1",
        lastActiveSessionId: "s1",
        lastSessionSnapshot: raw,
      });
      expect(seedSessionChatCacheFromPersisted()).toBeNull();
      expect(getSessionChatCache({ projectId: "p1", sessionId: "s1" })).toBeUndefined();
      // Independent selection state stays intact for normal session loading.
      expect(getAppStateSnapshot().lastActiveProjectId).toBe("p1");
      expect(getAppStateSnapshot().lastActiveSessionId).toBe("s1");
    }

    // Recovery via normal loading populates the session chat cache cleanly.
    const fresh = sampleSnapshot();
    putSessionChatCache(fresh);
    expect(getSessionChatCache({ projectId: "p1", sessionId: "s1" })?.messages.map((m) => m.id)).toEqual(["m1"]);
    clearSessionChatCacheForTests();
  });

  it("materializes valid multi-page, optional-kind, and empty snapshots on cold boot", () => {
    clearSessionChatCacheForTests();
    const base = sampleSnapshot();
    const pageRow = { ...row("m1", 1), ord: 1, role: "user" as const, content: "" };
    const tailRow = {
      ...row("m2", 2),
      ord: 2,
      role: "assistant" as const,
      kind: "progress_update" as const,
      content: "working",
    };
    const multiPage = trimSnapshotForPersist({
      ...base,
      transcript: {
        tail: [tailRow],
        pages: { "1:1": [pageRow] },
        hasTailGap: false,
        hasMoreBefore: false,
        hasMoreAfter: false,
      },
      messages: [pageRow, tailRow],
    });

    setAppStateSnapshot({ ...EMPTY_APP_STATE_V1, lastSessionSnapshot: multiPage });
    expect(seedSessionChatCacheFromPersisted()).toEqual({ projectId: "p1", sessionId: "s1" });
    expect(getSessionChatCache({ projectId: "p1", sessionId: "s1" })?.messages.map((m) => m.id)).toEqual([
      "m1",
      "m2",
    ]);

    clearSessionChatCacheForTests();
    const empty = trimSnapshotForPersist({
      ...base,
      transcript: {
        tail: [],
        pages: {},
        hasTailGap: false,
        hasMoreBefore: false,
        hasMoreAfter: false,
      },
      messages: [],
    });
    setAppStateSnapshot({ ...EMPTY_APP_STATE_V1, lastSessionSnapshot: empty });
    expect(seedSessionChatCacheFromPersisted()).toEqual({ projectId: "p1", sessionId: "s1" });
    expect(getSessionChatCache({ projectId: "p1", sessionId: "s1" })?.messages).toEqual([]);
    clearSessionChatCacheForTests();
  });
});
