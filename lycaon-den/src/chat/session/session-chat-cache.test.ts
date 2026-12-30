import { describe, expect, it, beforeEach, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import type { Message, Session, WorkerTask } from "../../api/types.ts";
import {
  SESSION_CHAT_CACHE_MAX,
  applySessionChatSnapshot,
  captureSessionChatFromStore,
  clearSessionChatCacheForTests,
  dropSessionChatCacheForProject,
  dropSessionChatCacheForSession,
  getSessionChatCache,
  putSessionChatCache,
  rememberSessionChatFromStore,
} from "./session-chat-cache.ts";
import { clearTranscriptEntryMemory } from "../transcript/presentation/transcript-entry.ts";
import { resetVisualArtifactSessionMemoryForTests } from "../visual/visual-artifact-reveal.ts";
import {
  getAppStateSnapshot,
  persistAppState,
  resetAppStateSnapshotForTests,
} from "../../store/app-state-snapshot.ts";
import { toSessionChatSnapshot, trimSnapshotForPersist } from "./session-chat-persist.ts";
import { applyMessageEvent } from "../transcript/projection/message-events.ts";
import { advanceTranscriptAnnouncement } from "../transcript/presentation/transcript-live-announcement.ts";
import type { SessionChatSnapshot } from "./session-chat-snapshot.ts";

const demoSession: Session = {
  mode: "agent" as const,
  started: true,
  root_session_id: "sess-a",
  id: "sess-a",
  owner_person_id: "00000000-0000-4000-8000-000000000002",
  project_id: "proj-1",
  workspace_path: "/tmp/demo",
  title: "Demo",
  posture: "build",
  status: "idle",
  created_at: "2025-01-01T00:00:00Z",
  activity_at: "2025-01-01T00:00:00Z",
  updated_at: "2025-01-01T00:00:00Z",
};

function sampleSnapshot(
  sessionId: string,
  touchedAt: number,
  projectId = "proj-1",
): SessionChatSnapshot {
  const messages = [
    { id: "m1", role: "user" as const, origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: `hello ${sessionId}`, created_at: "t", seq: 1 },
  ];
  return {
    scope: { projectId, sessionId },
    touchedAt,
    session: { ...demoSession, id: sessionId, project_id: projectId },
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

describe("session-chat-cache", () => {
  beforeEach(() => {
    clearSessionChatCacheForTests();
  });

  it("evicts oldest entries past SESSION_CHAT_CACHE_MAX", () => {
    for (let i = 0; i < SESSION_CHAT_CACHE_MAX + 2; i++) {
      putSessionChatCache(sampleSnapshot(`sess-${i}`, i));
    }
    expect(getSessionChatCache({ projectId: "proj-1", sessionId: "sess-0" })).toBeUndefined();
    expect(getSessionChatCache({ projectId: "proj-1", sessionId: "sess-1" })).toBeUndefined();
    expect(
      getSessionChatCache({
        projectId: "proj-1",
        sessionId: `sess-${SESSION_CHAT_CACHE_MAX + 1}`,
      }),
    ).toBeDefined();
  });

  it("captureSessionChatFromStore requires matching transcript session", () => {
    const store = createAppStore();
    store.actions.setCurrentSession(demoSession);
    store.actions.installTranscriptBaseline("sess-a", [], 0);
    const snap = captureSessionChatFromStore(store, {
      projectId: "proj-1",
      sessionId: "sess-a",
    });
    expect(snap?.messages).toEqual([]);
    store.actions.installTranscriptBaseline("sess-b", [], 0);
    expect(
      captureSessionChatFromStore(store, {
        projectId: "proj-1",
        sessionId: "sess-a",
      }),
    ).toBeNull();
  });

  it("restoreSessionChatSnapshot restores transcript and workflow slices", () => {
    const store = createAppStore();
    store.actions.setCurrentSession({ ...demoSession, id: "sess-b" });
    store.actions.installTranscriptBaseline("sess-b", [], 0);

    const cached = sampleSnapshot("sess-a", 1);
    store.actions.restoreSessionChatSnapshot(cached);

    expect(store.state.currentSession?.id).toBe("sess-a");
    expect(store.state.messages[0]?.content).toBe("hello sess-a");
    expect(store.state.transcriptSessionId).toBe("sess-a");
  });

  it("rememberSessionChatFromStore captures and restores queueDraft", () => {
    const store = createAppStore();
    store.actions.setCurrentSession(demoSession);
    store.actions.installTranscriptBaseline("sess-a", [], 0);
    const queue = { revision: 3, queue_items: [{ id: "q1", text: "queued", submitted_by: "person", created_at: "t" }], hold: false, sending: false };
    store.actions.setQueueDraft("sess-a", store.state.sessionViewEpoch, queue);
    expect(store.state.queueDraft?.revision).toBe(3);

    rememberSessionChatFromStore(store);
    const hit = getSessionChatCache({ projectId: "proj-1", sessionId: "sess-a" });
    expect(hit?.queueDraft).toEqual(queue);

    store.actions.clearChatForSessionSwitch("*");
    expect(store.state.queueDraft).toBeUndefined();

    store.actions.restoreSessionChatSnapshot(hit!);
    expect(store.state.queueDraft).toEqual(queue);
  });

  it("restoring a cached queue cannot replace a newer live queue", () => {
    const store = createAppStore();
    store.actions.setCurrentSession(demoSession);
    store.actions.installTranscriptBaseline("sess-a", [], 0);
    const queue = { revision: 3, queue_items: [], hold: false, sending: false };
    store.actions.setQueueDraft("sess-a", store.state.sessionViewEpoch, queue);
    rememberSessionChatFromStore(store);
    const snapshot = getSessionChatCache({ projectId: "proj-1", sessionId: "sess-a" })!;
    store.actions.setQueueDraft("sess-a", store.state.sessionViewEpoch, { ...queue, revision: 4 });
    store.actions.restoreSessionChatSnapshot(snapshot);
    expect(store.state.queueDraft?.revision).toBe(4);
    store.actions.setCurrentSession({ ...demoSession, id: "sess-b" });
    store.actions.setCurrentSession(demoSession);
    expect(store.state.queueDraft?.revision).toBe(4);
    store.actions.invalidateSessionViewRequests();
    store.actions.setQueueDraft("sess-a", store.state.sessionViewEpoch, { ...queue, revision: 1 });
    store.actions.restoreSessionChatSnapshot(snapshot);
    expect(store.state.queueDraft?.revision).toBe(1);
  });

  it("dropSessionChatCacheForProject evicts every session row for the project", () => {
    putSessionChatCache(sampleSnapshot("sess-a", 1, "proj-1"));
    putSessionChatCache(sampleSnapshot("sess-b", 2, "proj-1"));
    putSessionChatCache(sampleSnapshot("sess-c", 3, "proj-2"));
    dropSessionChatCacheForProject("proj-1");
    expect(getSessionChatCache({ projectId: "proj-1", sessionId: "sess-a" })).toBeUndefined();
    expect(getSessionChatCache({ projectId: "proj-1", sessionId: "sess-b" })).toBeUndefined();
    expect(getSessionChatCache({ projectId: "proj-2", sessionId: "sess-c" })).toBeDefined();
  });

  it("dropSessionChatCacheForSession evicts that session across projects", () => {
    putSessionChatCache(sampleSnapshot("sess-a", 1, "proj-1"));
    putSessionChatCache(sampleSnapshot("sess-a", 2, "proj-2"));
    putSessionChatCache(sampleSnapshot("sess-b", 3, "proj-1"));
    dropSessionChatCacheForSession("sess-a");
    expect(getSessionChatCache({ projectId: "proj-1", sessionId: "sess-a" })).toBeUndefined();
    expect(getSessionChatCache({ projectId: "proj-2", sessionId: "sess-a" })).toBeUndefined();
    expect(getSessionChatCache({ projectId: "proj-1", sessionId: "sess-b" })).toBeDefined();
  });

  it("applyMessageEvent refreshes the cached session snapshot when an assistant reply commits", () => {
    const store = createAppStore();
    store.actions.setCurrentSession(demoSession);
    store.actions.installTranscriptBaseline(
      "sess-a",
      [
        {
          id: "u1",
          role: "user",
          origin: "user",
          authority: "user",
          trust_tier: "trusted",
          content: "hello",
          created_at: "t",
          seq: 1,
        },
      ],
      1,
    );
    rememberSessionChatFromStore(store);

    applyMessageEvent(store, {
      session_id: "sess-a",
      op: "append",
      seq: 2,
      message: {
        id: "a1",
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "Part",
        status: "streaming",
        created_at: "t2",
        seq: 2,
      },
    });
    expect(
      getSessionChatCache({ projectId: "proj-1", sessionId: "sess-a" })?.messages.map(
        (m) => m.id,
      ),
    ).toEqual(["u1"]);

    applyMessageEvent(store, {
      session_id: "sess-a",
      op: "patch",
      seq: 3,
      message: {
        id: "a1",
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "Completed answer",
        status: "complete",
        created_at: "t2",
        seq: 3,
      },
    });
    const cached = getSessionChatCache({ projectId: "proj-1", sessionId: "sess-a" });
    expect(cached?.messages.map((m) => m.id)).toEqual(["u1", "a1"]);
    expect(cached?.messages[1]?.content).toBe("Completed answer");

    const restored = toSessionChatSnapshot(trimSnapshotForPersist(cached!));
    expect(restored).not.toBeNull();
    const initial = advanceTranscriptAnnouncement(
      undefined,
      "sess-a",
      restored!.messages,
    );
    expect(initial.announcement).toBeUndefined();
  });

  describe("applySessionChatSnapshot", () => {
    function damagedSnapshot(
      mutate: (snap: SessionChatSnapshot) => void,
    ): SessionChatSnapshot {
      const snap = sampleSnapshot("sess-damaged", 10, "proj-1");
      mutate(snap);
      return snap;
    }

    it.each([
      [
        "turnClocks with null entry",
        () => damagedSnapshot((s) => {
          (s as unknown as { turnClocks: unknown[] }).turnClocks = [null];
        }),
      ],
      [
        "turnLoads with null entry",
        () => damagedSnapshot((s) => {
          (s as unknown as { turnLoads: unknown[] }).turnLoads = [null];
        }),
      ],
      [
        "worker with non-string parent_session_id",
        () => damagedSnapshot((s) => {
          (s as unknown as { workers: unknown[] }).workers = [
            { id: "w-bad-parent", label: "Worker", parent_session_id: 5 },
          ];
        }),
      ],
      [
        "image attachment content_part with non-string media_type",
        () => damagedSnapshot((s) => {
          const msg = {
            ...s.messages[0]!,
            content_parts: [
              {
                origin: "attachment",
                attachment_kind: "image",
                artifact_id: "art-1",
                media_type: 5,
              },
            ],
          } as unknown as Message;
          s.messages = [msg];
          s.transcript.tail = [msg];
        }),
      ],
      [
        "assistant message with tool_calls [null]",
        () => damagedSnapshot((s) => {
          const msg = {
            id: "a-bad-tc",
            role: "assistant",
            origin: "model",
            authority: "none",
            trust_tier: "trusted",
            content: "calling tool",
            created_at: "t",
            seq: 2,
            tool_calls: [null],
          } as unknown as Message;
          s.messages = [msg];
          s.transcript.tail = [msg];
        }),
      ],
      [
        "worker with non-string child_session_id",
        () => damagedSnapshot((s) => {
          (s as unknown as { workers: unknown[] }).workers = [
            {
              id: "w-bad-child",
              label: "Worker",
              parent_session_id: "sess-damaged",
              child_session_id: 5,
            },
          ];
        }),
      ],
    ])("returns false, drops cache, warns once, and leaves store untouched on %s", (_label, build) => {
      clearTranscriptEntryMemory();
      resetVisualArtifactSessionMemoryForTests();
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      try {
        const store = createAppStore();
        const existingSession: Session = { ...demoSession, id: "sess-existing" };
        const existingMsg: Message = {
          id: "existing-msg",
          role: "user",
          origin: "user",
          authority: "user",
          trust_tier: "trusted",
          content: "existing",
          created_at: "t",
          seq: 1,
        };
        const existingWorker = {
          id: "existing-worker",
          label: "Existing",
          parent_session_id: "sess-existing",
          child_session_id: "child-existing",
        } as unknown as WorkerTask;
        store.actions.setCurrentSession(existingSession);
        store.actions.installTranscriptBaseline("sess-existing", [existingMsg], 1);
        store.actions.setWorkers([existingWorker]);
        const existingQueue = { revision: 9, queue_items: [], hold: false, sending: false };
        store.actions.setQueueDraft("sess-existing", store.state.sessionViewEpoch, existingQueue);

        const snap = build();
        putSessionChatCache(snap);
        expect(getSessionChatCache(snap.scope)).toBeDefined();
        resetAppStateSnapshotForTests();
        void persistAppState({
          lastActiveProjectId: snap.scope.projectId,
          lastActiveSessionId: snap.scope.sessionId,
          lastSessionSnapshot: { scope: snap.scope } as never,
        });
        expect(getAppStateSnapshot().lastSessionSnapshot).toBeDefined();

        expect(applySessionChatSnapshot(store, snap)).toBe(false);

        expect(warn).toHaveBeenCalledOnce();
        expect(getSessionChatCache(snap.scope)).toBeUndefined();
        expect(getAppStateSnapshot().lastSessionSnapshot).toBeUndefined();
        expect(store.state.currentSession?.id).toBe("sess-existing");
        expect(store.state.transcriptSessionId).toBe("sess-existing");
        expect(store.state.messages.map((m) => m.id)).toEqual(["existing-msg"]);
        expect(store.state.workers.map((w) => w.id)).toEqual(["existing-worker"]);
        expect(store.state.queueDraft?.revision).toBe(9);
      } finally {
        resetAppStateSnapshotForTests();
        warn.mockRestore();
      }
    });
  });
});
