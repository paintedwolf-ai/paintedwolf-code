import { createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { QueueDraft, QueueMutateRequest } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { clientIdentity } from "../../platform/connection/client-identity.ts";
import { createQueueController } from "./queue-controller.ts";

const testClient = () => clientIdentity();

let activeClient: LycaonClient | null = null;

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => activeClient,
}));

const flushPromises = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

function makeSession(id: string) {
  return {
    id,
    root_session_id: id,
    project_id: "proj-1",
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    posture: "build" as const,
    mode: "agent" as const,
    status: "idle" as const,
    started: true,
    created_at: "2026-01-01T00:00:00Z",
    activity_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  };
}

describe("createQueueController with real store and queue actions", () => {
  it("releases the old chat's arrange hold when switching chats before cleanup", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, {
      queue_items: [],
      hold: false,
      sending: false,
      revision: 5,
    });

    const hostState = new Map<string, { revision: number; hold: boolean; arranging: boolean }>([
      ["chat-a", { revision: 5, hold: false, arranging: false }],
      ["chat-b", { revision: 99, hold: false, arranging: false }],
    ]);
    const calls: Array<{ sessionId: string; body: QueueMutateRequest }> = [];

    const client = {
      getSessionQueue: vi.fn(async (sessionId: string): Promise<QueueDraft> => {
        const entry = hostState.get(sessionId) ?? { revision: 0, hold: false, arranging: false };
        return { queue_items: [], hold: entry.hold || entry.arranging, arranging_clients: entry.arranging ? [testClient()] : [], sending: false, revision: entry.revision };
      }),
      updateSessionQueue: vi.fn(async (sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
        calls.push({ sessionId, body });
        const entry = hostState.get(sessionId) ?? { revision: 0, hold: false, arranging: false };
        if (body.op === "hold" && body.transient) {
          // Transient arrange hold does not check expected_revision.
          entry.arranging = Boolean(body.hold);
          entry.revision += 1;
          hostState.set(sessionId, entry);
          return { queue_items: [], hold: entry.hold || entry.arranging, arranging_clients: entry.arranging ? [testClient()] : [], sending: false, revision: entry.revision };
        }
        if (body.expected_revision !== entry.revision) {
          throw new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
        }
        if (body.op === "hold") {
          entry.hold = Boolean(body.hold);
          if (!entry.hold) entry.arranging = false;
          entry.revision += 1;
        }
        hostState.set(sessionId, entry);
        return { queue_items: [], hold: entry.hold || entry.arranging, arranging_clients: entry.arranging ? [testClient()] : [], sending: false, revision: entry.revision };
      }),
    };
    activeClient = stubClient(client);

    const [sessionId, setSessionId] = createSignal("chat-a");
    let dispose!: () => void;
    const queue = createRoot((d) => {
      dispose = d;
      return createQueueController({ appStore, sessionId });
    });

    flush(() => queue.beginArrange());
    await flushPromises();
    expect(hostState.get("chat-a")?.arranging).toBe(true);

    // Switch to chat-b before chat-a's controller unmounts (simulating holdPresentedChat):
    // appStore.state.queueDraft now carries chat-b's revision (99), and sessionId is chat-b.
    appStore.actions.setCurrentSession(makeSession("chat-b"));
    appStore.actions.setQueueDraft("chat-b", appStore.state.sessionViewEpoch, {
      queue_items: [],
      hold: false,
      sending: false,
      revision: 99,
    });
    setSessionId("chat-b");

    dispose();
    await flushPromises();

    expect(calls).toHaveLength(2);
    expect(calls[0]).toEqual({
      sessionId: "chat-a",
      body: { op: "hold", hold: true, transient: true, client_id: testClient(), expected_revision: 5 },
    });
    expect(calls[1]).toEqual({
      sessionId: "chat-a",
      body: { op: "hold", hold: false, transient: true, client_id: testClient(), expected_revision: 99 },
    });
    expect(hostState.get("chat-a")?.arranging).toBe(false);
    expect(hostState.get("chat-b")?.arranging).toBe(false);
  });

  for (const kind of ["edit", "remove", "move"] as const) {
    it(`keeps arrange hold and skips endArrange and send when ${kind} conflicts`, async () => {
      const appStore = createAppStore();
      appStore.actions.setCurrentSession(makeSession("chat-a"));
      const initialItems = [
        { id: "p1", submitted_by: "u1", text: "first", created_at: "2026-01-01T00:00:00Z" },
        { id: "p2", submitted_by: "u1", text: "second", created_at: "2026-01-01T00:00:01Z" },
      ];
      appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, {
        queue_items: initialItems,
        hold: false,
        sending: false,
        revision: 5,
      });

      let hostRevision = 5;
      let hostArranging = false;
      const calls: QueueMutateRequest[] = [];
      let rejectMutation!: (err: Error) => void;
      let deferFirstMutation = true;
      const onSend = vi.fn();

      const client = {
        getSessionQueue: vi.fn(async (): Promise<QueueDraft> => ({
          queue_items: [
            { id: "p0", submitted_by: "u1", text: "replaced-first", created_at: "2026-01-01T00:00:02Z" },
            ...initialItems,
          ],
          hold: hostArranging,
          arranging_clients: hostArranging ? [testClient()] : [],
          sending: false,
          revision: hostRevision,
        })),
        updateSessionQueue: vi.fn(async (_sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
          calls.push(body);
          if (body.op === "hold" && body.transient) {
            hostArranging = Boolean(body.hold);
            hostRevision += 1;
            return { queue_items: initialItems, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision };
          }
          if ((body.op === "update" || body.op === "remove" || body.op === "reorder") && deferFirstMutation) {
            deferFirstMutation = false;
            return await new Promise<QueueDraft>((_resolve, reject) => {
              rejectMutation = reject;
            });
          }
          if (body.expected_revision !== hostRevision) {
            throw new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
          }
          hostRevision += 1;
          return { queue_items: initialItems, hold: false, sending: body.op === "send", revision: hostRevision };
        }),
      };
      activeClient = stubClient(client);

      const [sessionId] = createSignal("chat-a");
      let dispose!: () => void;
      const queue = createRoot((d) => {
        dispose = d;
        return createQueueController({ appStore, sessionId, onSend });
      });

      flush(() => queue.beginArrange());
      await flushPromises();
      expect(hostArranging).toBe(true);
      expect(appStore.state.queueDraft?.revision).toBe(6);

      // Simulate another writer advancing the queue to revision 7 before our mutation arrives.
      hostRevision = 7;
      let mutationPromise: Promise<boolean>;
      if (kind === "edit") {
        mutationPromise = queue.update("p1", "edited");
      } else if (kind === "remove") {
        mutationPromise = queue.remove("p1");
      } else {
        mutationPromise = queue.reorder(["p2", "p1"]);
      }
      flush(() => queue.endArrange());
      const sendPromise = queue.send();

      await flushPromises();
      rejectMutation(new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT));

      expect(await mutationPromise).toBe(false);
      expect(await sendPromise).toBe(false);
      await flushPromises();

      // Neither endArrange's hold release nor send ran; arrange hold remains active on host,
      // while arranging() reflects open editors/drags (false) so the user can still act.
      expect(calls.map((c) => c.op)).toEqual([
        "hold",
        kind === "edit" ? "update" : kind === "remove" ? "remove" : "reorder",
      ]);
      expect(hostArranging).toBe(true);
      expect(queue.arranging()).toBe(false);
      expect(onSend).not.toHaveBeenCalled();

      // After refresh to revision 7, a new explicit Send click flushes any
      // unsaved edit first (advancing revision to 8) and then sends.
      expect(appStore.state.queueDraft?.revision).toBe(7);
      expect(await queue.send()).toBe(true);
      expect(calls.at(-1)).toEqual({ op: "send", expected_revision: kind === "move" ? 7 : 8 });
      expect(onSend).toHaveBeenCalledTimes(1);

      dispose();
    });
  }

  it("chains predecessor revision across successful edit, endArrange, and send", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    const items = [{ id: "p1", submitted_by: "u1", text: "first", created_at: "2026-01-01T00:00:00Z" }];
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, {
      queue_items: items,
      hold: false,
      sending: false,
      revision: 5,
    });

    let hostRevision = 5;
    let hostArranging = false;
    const calls: QueueMutateRequest[] = [];
    const client = {
      getSessionQueue: vi.fn(),
      updateSessionQueue: vi.fn(async (_sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
        calls.push(body);
        if (body.op === "hold" && body.transient) {
          hostArranging = Boolean(body.hold);
          hostRevision += 1;
          return { queue_items: items, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision };
        }
        if (body.expected_revision !== hostRevision) {
          throw new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
        }
        hostRevision += 1;
        return { queue_items: items, hold: hostArranging, sending: body.op === "send", revision: hostRevision };
      }),
    };
    activeClient = stubClient(client);

    const [sessionId] = createSignal("chat-a");
    let dispose!: () => void;
    const queue = createRoot((d) => {
      dispose = d;
      return createQueueController({ appStore, sessionId });
    });

    flush(() => queue.beginArrange());
    await flushPromises();
    const updateOk = queue.update("p1", "edited");
    flush(() => queue.endArrange());
    const sendOk = queue.send();

    expect(await updateOk).toBe(true);
    expect(await sendOk).toBe(true);
    expect(calls).toEqual([
      { op: "hold", hold: true, transient: true, client_id: testClient(), expected_revision: 5 },
      { op: "update", item_ids: ["p1"], text: "edited", expected_revision: 6 },
      { op: "send", expected_revision: 7 },
    ]);
    expect(queue.arranging()).toBe(false);

    dispose();
  });

  it("keeps host hold active when editing B opens while A is saving", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    const items = [
      { id: "a", submitted_by: "u1", text: "first", created_at: "2026-01-01T00:00:00Z" },
      { id: "b", submitted_by: "u1", text: "second", created_at: "2026-01-01T00:00:01Z" },
    ];
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, {
      queue_items: items,
      hold: false,
      sending: false,
      revision: 5,
    });

    let hostRevision = 5;
    let hostArranging = false;
    const calls: QueueMutateRequest[] = [];
    let resolveA!: (draft: QueueDraft) => void;
    const client = {
      getSessionQueue: vi.fn(),
      updateSessionQueue: vi.fn(async (_sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
        calls.push(body);
        if (body.op === "hold" && body.transient) {
          hostArranging = Boolean(body.hold);
          hostRevision += 1;
          return { queue_items: items, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision };
        }
        if (body.op === "update" && body.item_ids?.[0] === "a") {
          return await new Promise<QueueDraft>((resolve) => {
            resolveA = resolve;
          });
        }
        hostRevision += 1;
        return { queue_items: items, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision };
      }),
    };
    activeClient = stubClient(client);

    const [sessionId] = createSignal("chat-a");
    let dispose!: () => void;
    const queue = createRoot((d) => {
      dispose = d;
      return createQueueController({ appStore, sessionId });
    });

    // Open editor A, save A (delayed), close A and immediately open editor B.
    flush(() => queue.beginArrange());
    await flushPromises();
    const saveA = queue.update("a", "first-edited");
    flush(() => queue.endArrange());
    flush(() => queue.beginArrange());
    expect(queue.arranging()).toBe(true);
    await flushPromises();

    // Resolve A's save while B is still open: host hold must NOT be released.
    hostRevision += 1;
    resolveA({ queue_items: items, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision });
    expect(await saveA).toBe(true);
    await flushPromises();
    expect(hostArranging).toBe(true);
    expect(queue.arranging()).toBe(true);
    expect(calls.filter((c) => c.op === "hold" && c.hold === false)).toHaveLength(0);

    // Closing B now releases the hold cleanly.
    flush(() => queue.endArrange());
    await flushPromises();
    expect(hostArranging).toBe(false);
    expect(queue.arranging()).toBe(false);
    expect(calls.filter((c) => c.op === "hold" && c.hold === false)).toHaveLength(1);

    dispose();
  });

  it("allows subsequent drag and release after a conflicted drag", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    const items = [
      { id: "a", submitted_by: "u1", text: "first", created_at: "2026-01-01T00:00:00Z" },
      { id: "b", submitted_by: "u1", text: "second", created_at: "2026-01-01T00:00:01Z" },
    ];
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, {
      queue_items: items,
      hold: false,
      sending: false,
      revision: 5,
    });

    let hostRevision = 5;
    let hostArranging = false;
    let failFirstReorder = true;
    const calls: QueueMutateRequest[] = [];
    const client = {
      getSessionQueue: vi.fn(async (): Promise<QueueDraft> => ({
        queue_items: items,
        hold: hostArranging,
        sending: false,
        revision: hostRevision,
      })),
      updateSessionQueue: vi.fn(async (_sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
        calls.push(body);
        if (body.op === "hold" && body.transient) {
          hostArranging = Boolean(body.hold);
          hostRevision += 1;
          return { queue_items: items, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision };
        }
        if (body.op === "reorder" && failFirstReorder) {
          failFirstReorder = false;
          hostRevision += 1;
          throw new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
        }
        hostRevision += 1;
        return { queue_items: items, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision };
      }),
    };
    activeClient = stubClient(client);

    const [sessionId] = createSignal("chat-a");
    let dispose!: () => void;
    const queue = createRoot((d) => {
      dispose = d;
      return createQueueController({ appStore, sessionId });
    });

    // First drag conflicts: hold stays active on host, arranging() returns to false.
    flush(() => queue.beginArrange());
    await flushPromises();
    const firstDrag = queue.reorder(["b", "a"]);
    flush(() => queue.endArrange());
    expect(await firstDrag).toBe(false);
    await flushPromises();
    expect(hostArranging).toBe(true);
    expect(queue.arranging()).toBe(false);

    // Second drag succeeds and releases the hold cleanly.
    flush(() => queue.beginArrange());
    expect(queue.arranging()).toBe(true);
    const secondDrag = queue.reorder(["b", "a"]);
    flush(() => queue.endArrange());
    expect(await secondDrag).toBe(true);
    await flushPromises();
    expect(hostArranging).toBe(false);
    expect(queue.arranging()).toBe(false);

    dispose();
  });

  it("does not let a transient hold response mask a concurrent revision bump before send", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    const items = [{ id: "a", submitted_by: "u1", text: "first", created_at: "2026-01-01T00:00:00Z" }];
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, {
      queue_items: items,
      hold: false,
      sending: false,
      revision: 5,
    });

    let hostRevision = 5;
    let hostArranging = false;
    const calls: QueueMutateRequest[] = [];
    const onSend = vi.fn();
    let resolveRelease!: (draft: QueueDraft) => void;

    const client = {
      getSessionQueue: vi.fn(async (): Promise<QueueDraft> => ({
        queue_items: [
          { id: "p0", submitted_by: "u1", text: "inserted-before", created_at: "2026-01-01T00:00:02Z" },
          ...items,
        ],
        hold: hostArranging,
        sending: false,
        revision: hostRevision,
      })),
      updateSessionQueue: vi.fn(async (_sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
        calls.push(body);
        if (body.op === "hold" && body.transient) {
          hostArranging = Boolean(body.hold);
          if (!body.hold) {
            // Concurrent writer bumped hostRevision from 6 to 7 before this release ran.
            hostRevision = 8;
            return await new Promise<QueueDraft>((resolve) => {
              resolveRelease = resolve;
            });
          }
          hostRevision += 1;
          return { queue_items: items, hold: hostArranging, arranging_clients: hostArranging ? [testClient()] : [], sending: false, revision: hostRevision };
        }
        if (body.expected_revision !== hostRevision) {
          throw new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
        }
        hostRevision += 1;
        return { queue_items: items, hold: false, sending: body.op === "send", revision: hostRevision };
      }),
    };
    activeClient = stubClient(client);

    const [sessionId] = createSignal("chat-a");
    let dispose!: () => void;
    const queue = createRoot((d) => {
      dispose = d;
      return createQueueController({ appStore, sessionId, onSend });
    });

    flush(() => queue.beginArrange());
    await flushPromises();
    expect(appStore.state.queueDraft?.revision).toBe(6);

    // User closes arrange and clicks Send while still seeing revision 6.
    flush(() => queue.endArrange());
    const sendPromise = queue.send();
    await flushPromises();

    resolveRelease({ queue_items: items, hold: false, sending: false, revision: 8 });
    expect(await sendPromise).toBe(false);
    await flushPromises();

    // Send must carry the user's seen revision (6), receive 409, refresh to 8, and not fire onSend.
    expect(calls.at(-1)).toEqual({ op: "send", expected_revision: 6 });
    expect(client.getSessionQueue).toHaveBeenCalledTimes(1);
    expect(appStore.state.queueDraft?.revision).toBe(8);
    expect(onSend).not.toHaveBeenCalled();

    dispose();
  });

  it("keeps pause stored when arrange hold answers late before pause and arrange ends", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    const items = [
      { id: "p1", submitted_by: "u1", text: "first", created_at: "2026-01-01T00:00:00Z" },
    ];
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, {
      queue_items: items,
      hold: false,
      sending: false,
      revision: 1,
    });

    let hostRevision = 1;
    let hostPaused = false;
    let hostArranging = false;
    let resolveLateHold!: (draft: QueueDraft) => void;
    let deferFirstHold = true;
    const client = {
      getSessionQueue: vi.fn(async (): Promise<QueueDraft> => ({
        queue_items: items,
        hold: hostPaused || hostArranging,
        sending: false,
        revision: hostRevision,
      })),
      updateSessionQueue: vi.fn(async (_sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
        if (body.op === "hold" && body.transient) {
          hostArranging = Boolean(body.hold);
          hostRevision += 1;
          const draft: QueueDraft = {
            queue_items: items,
            hold: hostPaused || hostArranging,
            arranging_clients: hostArranging ? [testClient()] : [],
            sending: false,
            revision: hostRevision,
          };
          if (deferFirstHold) {
            deferFirstHold = false;
            return await new Promise<QueueDraft>((resolve) => {
              resolveLateHold = resolve;
            });
          }
          return draft;
        }
        if (body.expected_revision !== hostRevision) {
          throw new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
        }
        if (body.op === "hold") {
          hostPaused = Boolean(body.hold);
          if (!hostPaused) hostArranging = false;
          hostRevision += 1;
        }
        return {
          queue_items: items,
          hold: hostPaused || hostArranging,
          sending: false,
          revision: hostRevision,
        };
      }),
    };
    activeClient = stubClient(client);

    const [sessionId] = createSignal("chat-a");
    let dispose!: () => void;
    const queue = createRoot((d) => {
      dispose = d;
      return createQueueController({ appStore, sessionId });
    });

    // Arrange begins (transient hold delayed), user clicks Pause, arrange ends.
    flush(() => queue.beginArrange());
    const pausePromise = queue.setPaused(true);
    flush(() => queue.endArrange());
    await flushPromises();

    // Late transient hold answers with revision 2; pause must build on revision 2.
    resolveLateHold({ queue_items: items, hold: true, arranging_clients: [testClient()], sending: false, revision: 2 });
    expect(await pausePromise).toBe(true);
    await flushPromises();

    // Load again: persistent pause is still set after arrange hold released.
    const reloaded = await client.getSessionQueue();
    expect(reloaded.hold).toBe(true);
    expect(hostPaused).toBe(true);
    expect(hostArranging).toBe(false);

    dispose();
  });
});
