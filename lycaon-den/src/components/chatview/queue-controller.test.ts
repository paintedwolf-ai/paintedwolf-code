import { createRoot, flush } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createQueueController } from "./queue-controller.ts";
import type { AppStore } from "../../store/app-state-model.ts";

const mocks = vi.hoisted(() => ({
  setQueueHold: vi.fn<(...args: unknown[]) => Promise<unknown>>(async (store, _client, _sid, hold, transient) => {
    const draft = (store as { state?: { queueDraft?: { arranging?: boolean } } })?.state?.queueDraft;
    if (draft && transient) draft.arranging = Boolean(hold);
    return undefined;
  }),
  fireQueueItemNow: vi.fn(async () => undefined),
  removeQueueItems: vi.fn(async () => undefined),
  linkQueueItems: vi.fn(async () => undefined),
  unlinkQueueItems: vi.fn(async () => undefined),
  reorderQueue: vi.fn(async () => undefined),
  updateQueueItem: vi.fn<(...args: unknown[]) => Promise<void>>(async () => undefined),
  sendQueue: vi.fn(async () => undefined),
  cancelQueueSend: vi.fn(async () => undefined),
}));

vi.mock("../../chat/actions/queue-actions.ts", () => mocks);

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => ({ id: "client" }),
}));

function makeController(hold = false, onSend?: () => void) {
  return createRoot((dispose) => {
    onTestFinished(dispose);
    return createQueueController({
      appStore: {
        state: {
          queueDraft: {
            queue_items: [{ id: "a", submitted_by: "u1", text: "alpha", created_at: "2026-01-01T00:00:00Z" }],
            hold,
            arranging: false,
            sending: false,
            revision: 1,
          },
        },
      } as unknown as AppStore,
      sessionId: () => "sess-1",
      onSend,
    });
  });
}

const flushPromises = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

describe("createQueueController", () => {
  it("beginArrange holds and endArrange releases its transient hold", async () => {
    mocks.setQueueHold.mockClear();
    const queue = makeController(false);
    flush(() => queue.beginArrange());
    await flushPromises();
    expect(queue.arranging()).toBe(true);
    expect(mocks.setQueueHold).toHaveBeenLastCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      true,
      true,
      1,
    );
    flush(() => queue.endArrange());
    await flushPromises();
    expect(queue.arranging()).toBe(false);
    expect(mocks.setQueueHold).toHaveBeenLastCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      false,
      true,
      1,
    );
  });

  it("arranging tracks its own transient hold independently of an explicit pause", async () => {
    mocks.setQueueHold.mockClear();
    const queue = makeController(true);
    flush(() => queue.beginArrange());
    flush(() => queue.endArrange());
    await flushPromises();
    expect(mocks.setQueueHold).toHaveBeenNthCalledWith(
      1,
      expect.anything(),
      expect.anything(),
      "sess-1",
      true,
      true,
      1,
    );
    expect(mocks.setQueueHold).toHaveBeenNthCalledWith(
      2,
      expect.anything(),
      expect.anything(),
      "sess-1",
      false,
      true,
      1,
    );
  });

  it("nested arranges release only once, on the last end", async () => {
    mocks.setQueueHold.mockClear();
    const queue = makeController(false);
    flush(() => queue.beginArrange());
    flush(() => queue.beginArrange());
    flush(() => queue.endArrange());
    await flushPromises();
    expect(queue.arranging()).toBe(true);
    expect(mocks.setQueueHold).toHaveBeenCalledTimes(1);
    flush(() => queue.endArrange());
    await flushPromises();
    expect(queue.arranging()).toBe(false);
    expect(mocks.setQueueHold).toHaveBeenLastCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      false,
      true,
      1,
    );
  });

  it("releases a live arrange-hold on teardown", async () => {
    let dispose!: () => void;
    const queue = createRoot((d) => {
      dispose = d;
      return createQueueController({
        appStore: { state: { queueDraft: { queue_items: [], hold: false, sending: false, revision: 1 } } } as unknown as AppStore,
        sessionId: () => "sess-1",
      });
    });
    flush(() => queue.beginArrange());
    await flushPromises();
    mocks.setQueueHold.mockClear();
    dispose();
    await flushPromises();
    expect(mocks.setQueueHold).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      false,
      true,
      1,
    );
  });

  it("pausing while arranging builds on the arrange hold's confirmed revision and still releases the transient hold", async () => {
    mocks.setQueueHold.mockClear();
    let rev = 1;
    mocks.setQueueHold.mockImplementation(async (store, _c, _sid, hold, transient) => {
      rev += 1;
      const draft = (store as { state?: { queueDraft?: { arranging?: boolean } } })?.state?.queueDraft;
      if (draft && transient) draft.arranging = Boolean(hold);
      return { queue_items: [], hold, arranging: Boolean(draft?.arranging), sending: false, revision: rev };
    });
    const queue = makeController(false);
    flush(() => queue.beginArrange());
    queue.setPaused(true);
    flush(() => queue.endArrange());
    await flushPromises();
    expect(mocks.setQueueHold).toHaveBeenNthCalledWith(
      1,
      expect.anything(),
      expect.anything(),
      "sess-1",
      true,
      true,
      1,
    );
    expect(mocks.setQueueHold).toHaveBeenNthCalledWith(
      2,
      expect.anything(),
      expect.anything(),
      "sess-1",
      true,
      false,
      2,
    );
    expect(mocks.setQueueHold).toHaveBeenNthCalledWith(
      3,
      expect.anything(),
      expect.anything(),
      "sess-1",
      false,
      true,
      3,
    );
    mocks.setQueueHold.mockReset();
    mocks.setQueueHold.mockImplementation(async (store, _c, _sid, hold, transient) => {
      const draft = (store as { state?: { queueDraft?: { arranging?: boolean } } })?.state?.queueDraft;
      if (draft && transient) draft.arranging = Boolean(hold);
      return undefined;
    });
  });

  it("serializes edit/reorder and endArrange so release sees the updated revision", async () => {
    mocks.setQueueHold.mockClear();
    mocks.updateQueueItem.mockClear();
    const state = { queueDraft: { queue_items: [], hold: false, arranging: false, sending: false, revision: 1 } };
    let resolveUpdate!: () => void;
    const seenRevisions: string[] = [];
    mocks.updateQueueItem.mockImplementationOnce(
      () =>
        new Promise<void>((resolve) => {
          seenRevisions.push(`update:${state.queueDraft.revision}`);
          resolveUpdate = () => {
            state.queueDraft.revision = 2;
            resolve();
          };
        }),
    );
    mocks.setQueueHold.mockImplementation(
      async (_s: unknown, _c: unknown, _sid: unknown, hold: unknown, transient: unknown) => {
        if (transient) state.queueDraft.arranging = Boolean(hold);
        seenRevisions.push(`hold(${String(hold)},${Boolean(transient)}):${state.queueDraft.revision}`);
      },
    );
    const queue = createRoot((dispose) => {
      onTestFinished(dispose);
      return createQueueController({
        appStore: { state } as unknown as AppStore,
        sessionId: () => "sess-1",
      });
    });

    flush(() => queue.beginArrange());
    await flushPromises();
    queue.update("item-1", "edited");
    flush(() => queue.endArrange());
    await flushPromises();
    // Release must not fire until update settles.
    expect(seenRevisions).toEqual(["hold(true,true):1", "update:1"]);
    resolveUpdate();
    await flushPromises();
    expect(seenRevisions).toEqual(["hold(true,true):1", "update:1", "hold(false,true):2"]);
    mocks.setQueueHold.mockImplementation(async (store, _c, _sid, hold, transient) => {
      const draft = (store as { state?: { queueDraft?: { arranging?: boolean } } })?.state?.queueDraft;
      if (draft && transient) draft.arranging = Boolean(hold);
      return undefined;
    });
  });

  it("send reports intent once when dispatched, and cancel does not report it", async () => {
    const onSend = vi.fn();
    const queue = makeController(false, onSend);
    await queue.send();
    expect(onSend).toHaveBeenCalledTimes(1);
    await queue.cancelSend();
    expect(onSend).toHaveBeenCalledTimes(1);
  });

  it("fireNow reports the explicit user send when dispatched", async () => {
    const onSend = vi.fn();
    const queue = makeController(false, onSend);
    await queue.fireNow("a");
    expect(onSend).toHaveBeenCalledTimes(1);
    expect(mocks.fireQueueItemNow).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      "a",
      1,
    );
  });

  it("routes item actions to the queue API", async () => {
    const queue = makeController(false);
    queue.fireNow("a");
    queue.remove("a");
    queue.reorder(["b", "a"]);
    queue.update("a", "edited");
    queue.send();
    queue.cancelSend();
    await flushPromises();
    expect(mocks.fireQueueItemNow).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      "a",
      1,
    );
    expect(mocks.removeQueueItems).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      ["a"],
      1,
    );
    expect(mocks.reorderQueue).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      ["b", "a"],
      1,
    );
    expect(mocks.updateQueueItem).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      "a",
      "edited",
      1,
    );
    expect(mocks.sendQueue).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      1,
    );
    expect(mocks.cancelQueueSend).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      "sess-1",
      1,
    );
  });
});
