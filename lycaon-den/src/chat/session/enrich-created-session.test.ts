import { afterEach, describe, expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  resetSessionSnapshotReads,
  refreshSessionSnapshot,
} from "../../api/session-snapshot-refresh.ts";
import {
  resetSessionEventRevisions,
  subscribeEvents,
} from "../../api/events.ts";
import { EVENT_TOPIC, SESSION_STATUS } from "../../api/vocab.generated.ts";
import type {
  EventEnvelope,
  LLMCallEvent,
  Message,
  Session,
  SessionBootstrap,
} from "../../api/types.ts";
import type { RecentsStore } from "../../store/recents-store.ts";
import { isChatActivityLive } from "./session-activity.ts";
import {
  bindCreatedSession,
  enrichCreatedSession,
} from "./session-lifecycle.ts";

const PROJECT_ID = "proj-1";
const SESSION_ID = "sess-1";
const OTHER_SESSION_ID = "sess-2";

function makeSession(
  id: string,
  overrides: Partial<Session> = {},
): Session {
  return {
    id,
    root_session_id: id,
    project_id: PROJECT_ID,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    mode: "agent",
    started: true,
    posture: "build",
    status: SESSION_STATUS.IDLE,
    created_at: "2026-12-13T05:00:00Z",
    updated_at: "2026-12-13T05:00:00Z",
    activity_at: "2026-12-13T05:00:00Z",
    current_turn: 1,
    compaction_generation: 0,
    untrusted_content: false,
    ...overrides,
  };
}

function makeBootstrap(
  session: Session,
  opts?: {
    activeLlmCall?: LLMCallEvent;
    activeLlmCallSeq?: number;
    activeLlmCallEpoch?: string;
    messages?: Message[];
    previews?: SessionBootstrap["previews"];
  },
): SessionBootstrap {
  return {
    event_cursor: "cur-1",
    session,
    active_llm_call: opts?.activeLlmCall,
    active_llm_call_seq: opts?.activeLlmCallSeq,
    active_llm_call_epoch: opts?.activeLlmCallEpoch,
    transcript: {
      messages: opts?.messages ?? [],
      turn_clocks: {},
      turn_loads: {},
      watermark: opts?.messages?.length ?? 0,
    },
    progress: { revision: 1, steps: [] },
    turn_clock: {
      session_id: session.id,
      running: session.status === SESSION_STATUS.BUSY,
      active_ms: 1000,
      work_ms: 1000,
      running_at:
        session.status === SESSION_STATUS.BUSY
          ? "2026-12-13T05:00:00Z"
          : undefined,
    },
    findings: { revision: 1, findings: [] },
    queue: { revision: 1, queue_items: [], hold: false, sending: false },
    coordinator: {},
    workers: [],
    checkpoints: [],
    background_outputs: [],
    previews: opts?.previews ?? [],
  };
}

function makeLlmCall(
  sessionId: string,
  overrides: Partial<LLMCallEvent> = {},
): LLMCallEvent {
  return {
    call_id: "call-1",
    session_id: sessionId,
    provider: "openai-1",
    model: "gpt-5",
    status: "active",
    seq: 2,
    wait_phase: "awaiting_response",
    started_at: "2026-12-13T05:00:00Z",
    writes: 1,
    tokens: {},
    ...overrides,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function createRecentsSpy() {
  const registered: { projectId: string; sessionId: string; title: string }[] = [];
  const recents = {
    registerSession: vi.fn(async (entry: { projectId: string; sessionId: string; title: string }) => {
      registered.push(entry);
    }),
  } as unknown as RecentsStore;
  return { recents, registered };
}

async function openLiveEventHarness(appStore: ReturnType<typeof createAppStore>) {
  const encoder = new TextEncoder();
  let controller!: ReadableStreamDefaultController<Uint8Array>;
  const opened = deferred<void>();
  let connectCount = 0;

  vi.stubGlobal(
    "fetch",
    vi.fn(async () => {
      connectCount++;
      const stream = new ReadableStream<Uint8Array>({
        start(c) {
          controller = c;
          opened.resolve();
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { "Content-Type": "text/event-stream" },
      });
    }),
  );

  const sub = subscribeEvents(
    { baseUrl: "http://127.0.0.1:8787", apiToken: "test-token" },
    PROJECT_ID,
    {},
    {
      storeActions: appStore.actions,
      appStore,
    },
  );
  await opened.promise;

  let nextId = 1;
  const push = async (envelope: EventEnvelope) => {
    const id = nextId++;
    controller.enqueue(
      encoder.encode(`id: ${id}\ndata: ${JSON.stringify(envelope)}\n\n`),
    );
    for (let i = 0; i < 6; i++) await Promise.resolve();
  };

  return {
    push,
    connectCount: () => connectCount,
    close: () => {
      void sub.close();
      try {
        controller.close();
      } catch {
        /* Stream already closed. */
      }
    },
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("enrichCreatedSession causal snapshot ordering", () => {
  it("preserves live busy status, prompt_pending, title, UI, LLM high water, and recents when a delayed idle bootstrap arrives after real SSE events", async () => {
    const appStore = createAppStore();
    resetSessionEventRevisions(appStore.actions);
    const liveUi = { summary: "live-ui-marker" } as unknown as Session["ui"];
    const staleUi = { summary: "stale-ui-marker" } as unknown as Session["ui"];
    bindCreatedSession(appStore, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));

    const sse = await openLiveEventHarness(appStore);
    const bootstrapGate = deferred<SessionBootstrap>();
    const client = stubClient({
      getSessionBootstrap: vi.fn(() => bootstrapGate.promise),
    });
    const { recents, registered } = createRecentsSpy();

    try {
      const enriching = enrichCreatedSession(
        appStore,
        client,
        SESSION_ID,
        [],
        { projectId: PROJECT_ID },
        recents,
      );

      // Deliver real SSE session + LLM_CALL events while bootstrap is in flight.
      await sse.push({
        topic: EVENT_TOPIC.SESSION,
        entity_revision: 5,
        data: {
          ...makeSession(SESSION_ID, {
            status: SESSION_STATUS.BUSY,
            prompt_pending: true,
            title: "Live active title",
            ui: liveUi,
          }),
          action: "updated",
        },
      } as EventEnvelope);
      await sse.push({
        topic: EVENT_TOPIC.LLM,
        data: makeLlmCall(SESSION_ID, { call_id: "call-live", seq: 4, status: "active" }),
      } as EventEnvelope);

      expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.BUSY);
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(true);

      // Resolve delayed stale idle bootstrap carrying older title, UI, and lower LLM seq.
      bootstrapGate.resolve(
        makeBootstrap(
          makeSession(SESSION_ID, {
            status: SESSION_STATUS.IDLE,
            prompt_pending: false,
            title: "Stale bootstrap title",
            ui: staleUi,
          }),
          {
            activeLlmCall: makeLlmCall(SESSION_ID, { call_id: "call-stale", seq: 1, status: "active" }),
            activeLlmCallSeq: 1,
          },
        ),
      );
      await enriching;

      expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.BUSY);
      expect(appStore.state.currentSession?.prompt_pending).toBe(true);
      expect(appStore.state.currentSession?.title).toBe("Live active title");
      expect(appStore.state.currentSession?.ui).toEqual(liveUi);
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(true);
      expect(appStore.state.sessionActivity[SESSION_ID]?.llmTurn?.callId).toBe("call-live");
      expect(registered).toEqual([
        { projectId: PROJECT_ID, sessionId: SESSION_ID, title: "Live active title" },
      ]);
    } finally {
      sse.close();
    }
  });

  it("preserves newer live idle state and clears prompt_pending when a delayed busy bootstrap arrives after a real SSE idle event", async () => {
    const appStore = createAppStore();
    resetSessionEventRevisions(appStore.actions);
    bindCreatedSession(
      appStore,
      makeSession(SESSION_ID, { status: SESSION_STATUS.BUSY, prompt_pending: true }),
    );

    const sse = await openLiveEventHarness(appStore);
    const bootstrapGate = deferred<SessionBootstrap>();
    const client = stubClient({
      getSessionBootstrap: vi.fn(() => bootstrapGate.promise),
    });
    const { recents, registered } = createRecentsSpy();

    try {
      const enriching = enrichCreatedSession(
        appStore,
        client,
        SESSION_ID,
        [],
        { projectId: PROJECT_ID },
        recents,
      );

      await sse.push({
        topic: EVENT_TOPIC.SESSION,
        entity_revision: 8,
        data: {
          ...makeSession(SESSION_ID, {
            status: SESSION_STATUS.IDLE,
            prompt_pending: false,
            title: "Completed turn title",
          }),
          action: "updated",
        },
      } as EventEnvelope);

      expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(false);

      bootstrapGate.resolve(
        makeBootstrap(
          makeSession(SESSION_ID, {
            status: SESSION_STATUS.BUSY,
            prompt_pending: true,
            title: "Older busy title",
          }),
        ),
      );
      await enriching;

      expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
      expect(appStore.state.currentSession?.prompt_pending).toBe(false);
      expect(appStore.state.currentSession?.title).toBe("Completed turn title");
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(false);
      expect(registered).toEqual([
        { projectId: PROJECT_ID, sessionId: SESSION_ID, title: "Completed turn title" },
      ]);
    } finally {
      sse.close();
    }
  });

  it("promotes preparing and pre-existing busy sessions when no superseding event occurs, and falls back on non-enterable bootstrap", async () => {
    // 1. preparing -> idle promotion with no event.
    const store1 = createAppStore();
    bindCreatedSession(store1, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));
    await enrichCreatedSession(
      store1,
      stubClient({
        getSessionBootstrap: vi.fn(async () =>
          makeBootstrap(makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "Ready" })),
        ),
      }),
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
    );
    expect(store1.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
    expect(store1.state.currentSession?.title).toBe("Ready");

    // 2. busy before read started -> newer idle bootstrap with no intervening event.
    const store2 = createAppStore();
    bindCreatedSession(store2, makeSession(SESSION_ID, { status: SESSION_STATUS.BUSY, prompt_pending: true }));
    await enrichCreatedSession(
      store2,
      stubClient({
        getSessionBootstrap: vi.fn(async () =>
          makeBootstrap(makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, prompt_pending: false })),
        ),
      }),
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
    );
    expect(store2.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
    expect(store2.state.currentSession?.prompt_pending).toBe(false);
    expect(isChatActivityLive(store2, SESSION_ID)).toBe(false);

    // 3. Fallback: non-enterable preparing bootstrap preserves live idle.
    const store3 = createAppStore();
    bindCreatedSession(store3, makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "Keep idle" }));
    await enrichCreatedSession(
      store3,
      stubClient({
        getSessionBootstrap: vi.fn(async () =>
          makeBootstrap(makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING })),
        ),
      }),
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
    );
    expect(store3.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
  });

  it("does not strand a preparing session when an overlapping refresh fails or activity changes in flight", async () => {
    const appStore = createAppStore();
    bindCreatedSession(appStore, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));

    const bootstrapGate = deferred<SessionBootstrap>();
    const client = stubClient({
      getSessionBootstrap: vi.fn(() => bootstrapGate.promise),
      getSession: vi.fn(async () => {
        throw new Error("transient refresh failure");
      }),
    });

    const enriching = enrichCreatedSession(
      appStore,
      client,
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
    );

    // Overlapping request invalidates the snapshot read slot and then fails.
    await expect(refreshSessionSnapshot(appStore, client, SESSION_ID)).rejects.toThrow(
      "transient refresh failure",
    );
    expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.PREPARING);

    // Original bootstrap resolves with enterable idle: must promote out of preparing.
    bootstrapGate.resolve(
      makeBootstrap(makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "Unstranded" })),
    );
    await enriching;

    expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
    expect(appStore.state.currentSession?.title).toBe("Unstranded");
  });

  it("rejects installation of the entire obsolete response after a backend reset even for the same session ID", async () => {
    const appStore = createAppStore();
    bindCreatedSession(
      appStore,
      makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "Fresh backend title" }),
    );
    const epochBefore = appStore.state.sessionViewEpoch;

    const bootstrapGate = deferred<SessionBootstrap>();
    const client = stubClient({
      getSessionBootstrap: vi.fn(() => bootstrapGate.promise),
    });
    const { recents, registered } = createRecentsSpy();

    const enriching = enrichCreatedSession(
      appStore,
      client,
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
      recents,
    );

    // Simulate backend generation reset while keeping the same session ID in store.
    resetSessionSnapshotReads(appStore.actions);

    bootstrapGate.resolve(
      makeBootstrap(
        makeSession(SESSION_ID, {
          status: SESSION_STATUS.BUSY,
          title: "Obsolete backend title",
        }),
        {
          messages: [
            {
              id: "msg-obsolete",
              role: "assistant",
              content: "obsolete message",
              origin: "model",
              authority: "none",
              trust_tier: "trusted",
              created_at: "2026-12-13T05:00:00Z",
              seq: 1,
            },
          ],
        },
      ),
    );
    await enriching;

    expect(appStore.state.sessionViewEpoch).toBe(epochBefore);
    expect(appStore.state.currentSession?.title).toBe("Fresh backend title");
    expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
    expect(appStore.state.messages).toHaveLength(0);
    expect(registered).toHaveLength(0);
  });

  it("aborts across large transcript yield when scope changes and cleans up snapshot slot on reject and cancellation", async () => {
    const appStore = createAppStore();
    bindCreatedSession(appStore, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));

    // 1. Rejecting bootstrap must clean up in finally so a subsequent snapshot read succeeds.
    await expect(
      enrichCreatedSession(
        appStore,
        stubClient({
          getSessionBootstrap: vi.fn(async () => {
            throw new Error("bootstrap network error");
          }),
        }),
        SESSION_ID,
        [],
        { projectId: PROJECT_ID },
      ),
    ).rejects.toThrow("bootstrap network error");

    await refreshSessionSnapshot(
      appStore,
      stubClient({
        getSession: vi.fn(async () =>
          makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "After reject" }),
        ),
      }),
      SESSION_ID,
    );
    expect(appStore.state.currentSession?.title).toBe("After reject");

    // 2. Cancelled bootstrap across large-transcript rAF yield must not install transcript or auxiliary chrome.
    let rafCallback: FrameRequestCallback | undefined;
    vi.stubGlobal(
      "requestAnimationFrame",
      vi.fn((cb: FrameRequestCallback) => {
        rafCallback = cb;
        return 1;
      }),
    );

    const largeMessage: Message = {
      id: "msg-large",
      role: "assistant",
      content: "x".repeat(100_000),
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      created_at: "2026-12-13T05:00:00Z",
      seq: 1,
    };

    let applyAllowed = true;
    const enriching = enrichCreatedSession(
      appStore,
      stubClient({
        getSessionBootstrap: vi.fn(async () =>
          makeBootstrap(makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE }), {
            messages: [largeMessage],
          }),
        ),
      }),
      SESSION_ID,
      [],
      { projectId: PROJECT_ID, shouldApply: () => applyAllowed },
    );

    await vi.waitFor(() => expect(rafCallback).toBeDefined());
    // Switch session and revoke scope during the transcript yield.
    applyAllowed = false;
    bindCreatedSession(appStore, makeSession(OTHER_SESSION_ID, { status: SESSION_STATUS.IDLE }));
    rafCallback!(0);
    await enriching;

    expect(appStore.state.currentSession?.id).toBe(OTHER_SESSION_ID);
    expect(appStore.state.messages).toHaveLength(0);
  });
});
