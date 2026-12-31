import { afterEach, describe, expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import type { LycaonClient } from "../../api/client.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  hasPendingSessionSnapshotRead,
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
    turnClock?: SessionBootstrap["turn_clock"];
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
    turn_clock: opts?.turnClock ?? {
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

function makeClient(overrides: Partial<LycaonClient> = {}) {
  return stubClient({
    getActiveWorkflowRun: vi.fn(async () => ({ run: null })),
    listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
    listWorkflows: vi.fn(async () => []),
    listBlueprints: vi.fn(async () => []),
    ...overrides,
  });
}

async function openLiveEventHarness(appStore: ReturnType<typeof createAppStore>) {
  const queue: { comment?: string; data?: string }[] = [];
  let wake: (() => void) | null = null;
  let closed = false;
  const opened = deferred<void>();

  async function* stream() {
    yield { comment: "connected" };
    while (!closed) {
      while (queue.length > 0) {
        yield queue.shift()!;
      }
      await new Promise<void>((resolve) => {
        wake = resolve;
      });
      wake = null;
    }
  }

  const sub = subscribeEvents(
    { baseUrl: "http://127.0.0.1:8787", apiToken: "test-token" },
    PROJECT_ID,
    {},
    {
      connect: () => stream(),
      onOpen: () => opened.resolve(),
      storeActions: appStore.actions,
      appStore,
    },
  );
  await opened.promise;

  let nextId = 1;
  const push = async (
    topic: EventEnvelope["topic"],
    data: Record<string, unknown>,
    entityRevision?: number,
  ) => {
    const id = nextId++;
    const envelope = {
      v: 1,
      event_id: `ev-${id}`,
      cursor: `cur-${id}`,
      topic,
      published_at: "2026-12-13T05:00:00Z",
      scope: { kind: "session", project_id: PROJECT_ID, session_id: SESSION_ID },
      ...(entityRevision !== undefined ? { entity_revision: entityRevision } : {}),
      data,
    };
    queue.push({ data: JSON.stringify(envelope) });
    wake?.();
    await Promise.resolve();
  };

  return {
    push,
    close: () => {
      closed = true;
      wake?.();
      void sub.close();
    },
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("enrichCreatedSession causal snapshot ordering", () => {
  it("preserves every event-written session field, turn clock, LLM high water, and recents when a delayed idle bootstrap arrives after real SSE events", async () => {
    const appStore = createAppStore();
    resetSessionEventRevisions(appStore.actions);
    const liveUi = { summary: "live-ui-marker" } as unknown as Session["ui"];
    const staleUi = { summary: "stale-ui-marker" } as unknown as Session["ui"];
    bindCreatedSession(appStore, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));

    const sse = await openLiveEventHarness(appStore);
    const bootstrapGate = deferred<SessionBootstrap>();
    const client = makeClient({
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

      // Deliver real SSE session, turn_clock, and LLM events while bootstrap is in flight.
      await sse.push(
        EVENT_TOPIC.SESSION,
        {
          ...makeSession(SESSION_ID, {
            status: SESSION_STATUS.BUSY,
            prompt_pending: true,
            title: "Live active title",
            ui: liveUi,
            current_turn: 7,
            untrusted_content: true,
          }),
          action: "updated",
        },
        5,
      );
      await sse.push(EVENT_TOPIC.TURN_CLOCK, {
        session_id: SESSION_ID,
        turn: 7,
        running: true,
        active_ms: 4200,
        work_ms: 3900,
        running_at: "2026-12-13T05:01:00Z",
      });
      await sse.push(
        EVENT_TOPIC.LLM,
        makeLlmCall(SESSION_ID, { call_id: "call-live", seq: 4, status: "active" }),
      );

      await vi.waitFor(() => {
        expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.BUSY);
        expect(appStore.state.turnClock?.active_ms).toBe(4200);
        expect(appStore.state.sessionActivity[SESSION_ID]?.llmTurn?.callId).toBe("call-live");
      });
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(true);

      // Resolve delayed stale idle bootstrap carrying older turn, untrusted_content, clock, title, UI, and LLM seq.
      bootstrapGate.resolve(
        makeBootstrap(
          makeSession(SESSION_ID, {
            status: SESSION_STATUS.IDLE,
            prompt_pending: false,
            title: "Stale bootstrap title",
            ui: staleUi,
            current_turn: 1,
            untrusted_content: false,
          }),
          {
            activeLlmCall: makeLlmCall(SESSION_ID, { call_id: "call-stale", seq: 1, status: "active" }),
            activeLlmCallSeq: 1,
            turnClock: {
              session_id: SESSION_ID,
              running: false,
              active_ms: 100,
              work_ms: 100,
            },
          },
        ),
      );
      await enriching;

      expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.BUSY);
      expect(appStore.state.currentSession?.prompt_pending).toBe(true);
      expect(appStore.state.currentSession?.title).toBe("Live active title");
      expect(appStore.state.currentSession?.ui).toEqual(liveUi);
      expect(appStore.state.currentSession?.current_turn).toBe(7);
      expect(appStore.state.currentSession?.untrusted_content).toBe(true);
      expect(appStore.state.turnClock?.active_ms).toBe(4200);
      expect(appStore.state.turnClock?.running).toBe(true);
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(true);
      expect(appStore.state.sessionActivity[SESSION_ID]?.llmTurn?.callId).toBe("call-live");
      expect(registered).toEqual([
        { projectId: PROJECT_ID, sessionId: SESSION_ID, title: "Live active title" },
      ]);
    } finally {
      sse.close();
    }
  });

  it("preserves newer live idle state, turn number, untrusted_content, and turn clock when a delayed busy bootstrap arrives after a real SSE idle event", async () => {
    const appStore = createAppStore();
    resetSessionEventRevisions(appStore.actions);
    bindCreatedSession(
      appStore,
      makeSession(SESSION_ID, { status: SESSION_STATUS.BUSY, prompt_pending: true }),
    );

    const sse = await openLiveEventHarness(appStore);
    const bootstrapGate = deferred<SessionBootstrap>();
    const client = makeClient({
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

      await sse.push(
        EVENT_TOPIC.SESSION,
        {
          ...makeSession(SESSION_ID, {
            status: SESSION_STATUS.IDLE,
            prompt_pending: false,
            title: "Completed turn title",
            current_turn: 4,
            untrusted_content: true,
          }),
          action: "updated",
        },
        8,
      );
      await sse.push(EVENT_TOPIC.TURN_CLOCK, {
        session_id: SESSION_ID,
        turn: 4,
        running: false,
        active_ms: 2500,
        work_ms: 2100,
      });

      await vi.waitFor(() => {
        expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
        expect(appStore.state.turnClock?.active_ms).toBe(2500);
      });
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(false);

      bootstrapGate.resolve(
        makeBootstrap(
          makeSession(SESSION_ID, {
            status: SESSION_STATUS.BUSY,
            prompt_pending: true,
            title: "Older busy title",
            current_turn: 2,
            untrusted_content: false,
          }),
        ),
      );
      await enriching;

      expect(appStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
      expect(appStore.state.currentSession?.prompt_pending).toBe(false);
      expect(appStore.state.currentSession?.title).toBe("Completed turn title");
      expect(appStore.state.currentSession?.current_turn).toBe(4);
      expect(appStore.state.currentSession?.untrusted_content).toBe(true);
      expect(appStore.state.turnClock?.active_ms).toBe(2500);
      expect(appStore.state.turnClock?.running).toBe(false);
      expect(isChatActivityLive(appStore, SESSION_ID)).toBe(false);
      expect(registered).toEqual([
        { projectId: PROJECT_ID, sessionId: SESSION_ID, title: "Completed turn title" },
      ]);
    } finally {
      sse.close();
    }
  });

  it("promotes preparing and pre-existing busy sessions when no superseding event occurs, and falls back on non-enterable bootstrap", async () => {
    const store1 = createAppStore();
    bindCreatedSession(store1, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));
    await enrichCreatedSession(
      store1,
      makeClient({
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

    const store2 = createAppStore();
    bindCreatedSession(store2, makeSession(SESSION_ID, { status: SESSION_STATUS.BUSY, prompt_pending: true }));
    await enrichCreatedSession(
      store2,
      makeClient({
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

    const store3 = createAppStore();
    bindCreatedSession(store3, makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "Keep idle" }));
    await enrichCreatedSession(
      store3,
      makeClient({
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

  it("does not strand a busy or preparing session when an overlapping second read fails without applying data", async () => {
    // 1. Busy chat + failed overlapping refresh -> valid idle bootstrap must still settle to idle.
    const busyStore = createAppStore();
    bindCreatedSession(
      busyStore,
      makeSession(SESSION_ID, { status: SESSION_STATUS.BUSY, prompt_pending: true }),
    );
    const busyGate = deferred<SessionBootstrap>();
    const busyClient = makeClient({
      getSessionBootstrap: vi.fn(() => busyGate.promise),
      getSession: vi.fn(async () => {
        throw new Error("transient refresh failure");
      }),
    });

    const enrichingBusy = enrichCreatedSession(
      busyStore,
      busyClient,
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
    );

    await expect(refreshSessionSnapshot(busyStore, busyClient, SESSION_ID)).rejects.toThrow(
      "transient refresh failure",
    );
    expect(busyStore.state.currentSession?.status).toBe(SESSION_STATUS.BUSY);

    busyGate.resolve(
      makeBootstrap(
        makeSession(SESSION_ID, {
          status: SESSION_STATUS.IDLE,
          prompt_pending: false,
          title: "Recovered idle",
        }),
      ),
    );
    await enrichingBusy;

    expect(busyStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
    expect(busyStore.state.currentSession?.prompt_pending).toBe(false);
    expect(busyStore.state.currentSession?.title).toBe("Recovered idle");
    expect(isChatActivityLive(busyStore, SESSION_ID)).toBe(false);

    // 2. Preparing chat + failed overlapping refresh -> valid idle bootstrap promotes out of preparing.
    const prepStore = createAppStore();
    bindCreatedSession(prepStore, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));
    const prepGate = deferred<SessionBootstrap>();
    const prepClient = makeClient({
      getSessionBootstrap: vi.fn(() => prepGate.promise),
      getSession: vi.fn(async () => {
        throw new Error("transient refresh failure");
      }),
    });

    const enrichingPrep = enrichCreatedSession(
      prepStore,
      prepClient,
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
    );
    await expect(refreshSessionSnapshot(prepStore, prepClient, SESSION_ID)).rejects.toThrow(
      "transient refresh failure",
    );
    prepGate.resolve(
      makeBootstrap(makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "Unstranded" })),
    );
    await enrichingPrep;

    expect(prepStore.state.currentSession?.status).toBe(SESSION_STATUS.IDLE);
    expect(prepStore.state.currentSession?.title).toBe("Unstranded");
  });

  it("rejects installation of the entire obsolete response after a backend reset even for the same session ID", async () => {
    const appStore = createAppStore();
    bindCreatedSession(
      appStore,
      makeSession(SESSION_ID, { status: SESSION_STATUS.IDLE, title: "Fresh backend title" }),
    );
    const epochBefore = appStore.state.sessionViewEpoch;

    const bootstrapGate = deferred<SessionBootstrap>();
    const client = makeClient({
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

  it("releases the pending snapshot read slot on reject and on cancellation across large transcript yield", async () => {
    const appStore = createAppStore();
    bindCreatedSession(appStore, makeSession(SESSION_ID, { status: SESSION_STATUS.PREPARING }));

    // 1. Observe the pending slot while bootstrap is in flight, and verify it is released on rejection.
    const failingGate = deferred<SessionBootstrap>();
    const failingEnrich = enrichCreatedSession(
      appStore,
      makeClient({
        getSessionBootstrap: vi.fn(() => failingGate.promise),
      }),
      SESSION_ID,
      [],
      { projectId: PROJECT_ID },
    );
    expect(hasPendingSessionSnapshotRead(appStore.actions, SESSION_ID)).toBe(true);
    failingGate.reject(new Error("bootstrap network error"));
    await expect(failingEnrich).rejects.toThrow("bootstrap network error");
    expect(hasPendingSessionSnapshotRead(appStore.actions, SESSION_ID)).toBe(false);

    // 2. Cancelled bootstrap across large-transcript rAF yield must neither install transcript nor leak the slot.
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
      makeClient({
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
    expect(hasPendingSessionSnapshotRead(appStore.actions, SESSION_ID)).toBe(true);
    applyAllowed = false;
    bindCreatedSession(appStore, makeSession(OTHER_SESSION_ID, { status: SESSION_STATUS.IDLE }));
    rafCallback!(0);
    await enriching;

    expect(hasPendingSessionSnapshotRead(appStore.actions, SESSION_ID)).toBe(false);
    expect(appStore.state.currentSession?.id).toBe(OTHER_SESSION_ID);
    expect(appStore.state.messages).toHaveLength(0);
  });
});
