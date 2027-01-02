// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { QueuePopover } from "./QueuePopover.tsx";
import { createQueueController } from "./queue-controller.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { clientIdentity } from "../../platform/connection/client-identity.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { QueueDraft, QueueItem, QueueMutateRequest, Session } from "../../api/types.ts";

function makeSession(id: string, projectId = "proj-1"): Session {
  return {
    mode: "agent",
    started: true,
    root_session_id: id,
    id,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: projectId,
    posture: "build",
    status: "busy",
    created_at: "2026-12-28T00:00:00Z",
    activity_at: "2026-12-28T00:00:00Z",
    updated_at: "2026-12-28T00:00:00Z",
  };
}

function makeItem(id: string, text: string): QueueItem {
  return {
    submitted_by: "00000000-0000-4000-8000-000000000002",
    id,
    text,
    created_at: "2026-12-28T00:00:00Z",
  };
}

type DeferredCall = {
  sessionId: string;
  body: QueueMutateRequest;
  resolve: () => void;
  fail: (err: Error) => void;
};

/** Stateful compare-and-swap queue server fixture with optional manual gating. */
function createStatefulQueueFixture(initial: Record<string, QueueDraft>, opts?: { manualGate?: boolean }) {
  const states = new Map<string, QueueDraft>(
    Object.entries(initial).map(([sid, d]) => [sid, structuredClone(d)]),
  );
  const calls: Array<{ sessionId: string; body: QueueMutateRequest }> = [];
  const pending: DeferredCall[] = [];
  let failNextUpdate: ((sessionId: string, body: QueueMutateRequest) => Error | null) | undefined;

  const apply = (sessionId: string, body: QueueMutateRequest): QueueDraft => {
    const current = states.get(sessionId);
    if (!current) throw new Error(`unknown session ${sessionId}`);
    const arranging = body.op === "hold" && body.transient === true;
    if (!arranging && body.expected_revision !== current.revision) {
      throw new LycaonApiError("Revision conflict", 409, "queue_revision_conflict");
    }
    const next = structuredClone(current);
    next.revision += 1;
    switch (body.op) {
      case "hold":
        if (arranging) {
          const others = (next.arranging_clients ?? []).filter((id) => id !== body.client_id);
          next.arranging_clients = body.hold ? [...others, body.client_id!] : others;
        } else {
          next.hold = Boolean(body.hold);
        }
        break;
      case "update": {
        const targetId = body.item_ids?.[0];
        const target = next.queue_items.find((it) => it.id === targetId);
        if (target && body.text !== undefined) target.text = body.text;
        break;
      }
      case "remove": {
        const drop = new Set(body.item_ids ?? []);
        next.queue_items = next.queue_items.filter((it) => !drop.has(it.id));
        break;
      }
      case "reorder": {
        const byId = new Map(next.queue_items.map((it) => [it.id, it]));
        next.queue_items = (body.item_ids ?? []).map((id) => byId.get(id)!).filter(Boolean);
        break;
      }
      default:
        break;
    }
    states.set(sessionId, next);
    return structuredClone(next);
  };

  const client = stubClient({
    getSessionQueue: vi.fn(async (sessionId: string) => {
      const current = states.get(sessionId);
      if (!current) throw new Error(`unknown session ${sessionId}`);
      return structuredClone(current);
    }),
    updateSessionQueue: vi.fn((sessionId: string, body: QueueMutateRequest) => {
      calls.push({ sessionId, body: structuredClone(body) });
      const forcedErr = failNextUpdate?.(sessionId, body) ?? null;
      if (!opts?.manualGate) {
        if (forcedErr) return Promise.reject(forcedErr);
        try {
          return Promise.resolve(apply(sessionId, body));
        } catch (err) {
          return Promise.reject(err instanceof Error ? err : new Error(String(err)));
        }
      }
      return new Promise<QueueDraft>((resolve, reject) => {
        pending.push({
          sessionId,
          body: structuredClone(body),
          resolve: () => {
            if (forcedErr) {
              reject(forcedErr);
              return;
            }
            try {
              resolve(apply(sessionId, body));
            } catch (err) {
              reject(err instanceof Error ? err : new Error(String(err)));
            }
          },
          fail: (err) => reject(err),
        });
      });
    }),
  });

  return {
    client,
    calls,
    pending,
    state: (sid: string) => states.get(sid)!,
    setFailNextUpdate: (fn: typeof failNextUpdate) => { failNextUpdate = fn; },
  };
}

/** The request that starts or ends this window's arranging hold. */
const arrangeHold = (hold: boolean, expectedRevision: number) =>
  ({ op: "hold", hold, transient: true, client_id: clientIdentity(), expected_revision: expectedRevision });

const isArranging = (draft: QueueDraft | null | undefined) => Boolean(draft?.arranging_clients?.includes(clientIdentity()));

describe("QueuePopover arrangement mutation serialization", () => {
  afterEach(() => {
    registerNoticePublisher(null);
    setLycaonClientForTest(null);
  });

  it("serializes fast Enter before initial hold settles so all revisions match without conflict", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("sess-1"));
    const initial: QueueDraft = {
      revision: 1,
      hold: false,
      sending: false,
      queue_items: [makeItem("item-1", "original")],
    };
    appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch, initial);
    const fixture = createStatefulQueueFixture({ "sess-1": initial }, { manualGate: true });
    setLycaonClientForTest(fixture.client);
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const [sessionId] = createSignal("sess-1");
    render(() => {
      const controller = createQueueController({ appStore, sessionId });
      return (
        <QueuePopover
          items={appStore.state.queueDraft?.queue_items ?? []}
          running
          paused={appStore.state.queueDraft?.hold ?? false}
          sending={false}
          arranging={controller.arranging()}
          onBeginArrange={controller.beginArrange}
          onEndArrange={controller.endArrange}
          onSetPaused={controller.setPaused}
          onFireNow={controller.fireNow}
          onRemove={controller.remove}
          onUpdate={controller.update}
          unsavedText={controller.unsavedText}
          onDraftText={controller.setDraftText}
          onDiscardDraft={controller.discardDraft}
          onReorder={controller.reorder}
          onLink={controller.link}
          onUnlink={controller.unlink}
          onSend={controller.send}
          onCancelSend={controller.cancelSend}
          sendWaitingOnApproval={false}
        />
      );
    });

    // Click edit (fires hold: true with rev 1, held open).
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(true, 1));

    // Type and press Enter BEFORE initial hold: true settles!
    const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input.value = "updated text";
    fireEvent.input(input);
    flush(() => fireEvent.keyDown(input, { key: "Enter" }));
    // Still only 1 in-flight transport call for sess-1 (update + release queued behind hold).
    expect(fixture.pending).toHaveLength(1);

    // Resolve hold: true (rev 1 -> 2) -> update dispatches with rev 2.
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual({
      op: "update", item_ids: ["item-1"], text: "updated text", expected_revision: 2,
    });

    // Resolve update (rev 2 -> 3) -> release hold: false dispatches with rev 3.
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(false, 3));

    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(fixture.state("sess-1").revision).toBe(4));
    expect(isArranging(fixture.state("sess-1"))).toBe(false);
    expect(fixture.state("sess-1").queue_items[0]?.text).toBe("updated text");
    expect([...notices.index().values()].flat()).toEqual([]);
  });

  it("serializes blur save and releases transient hold on unmount", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("sess-1"));
    const initial: QueueDraft = {
      revision: 1,
      hold: false,
      sending: false,
      queue_items: [makeItem("item-1", "before blur")],
    };
    appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch, initial);
    const fixture = createStatefulQueueFixture({ "sess-1": initial });
    setLycaonClientForTest(fixture.client);

    const [sessionId] = createSignal("sess-1");
    const { unmount } = render(() => {
      const controller = createQueueController({ appStore, sessionId });
      return (
        <QueuePopover
          items={appStore.state.queueDraft?.queue_items ?? []}
          running
          paused={appStore.state.queueDraft?.hold ?? false}
          sending={false}
          arranging={controller.arranging()}
          onBeginArrange={controller.beginArrange}
          onEndArrange={controller.endArrange}
          onSetPaused={controller.setPaused}
          onFireNow={controller.fireNow}
          onRemove={controller.remove}
          onUpdate={controller.update}
          unsavedText={controller.unsavedText}
          onDraftText={controller.setDraftText}
          onDiscardDraft={controller.discardDraft}
          onReorder={controller.reorder}
          onLink={controller.link}
          onUnlink={controller.unlink}
          onSend={controller.send}
          onCancelSend={controller.cancelSend}
          sendWaitingOnApproval={false}
        />
      );
    });

    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input.value = "after blur";
    fireEvent.input(input);
    flush(() => fireEvent.blur(input));

    await waitFor(() => expect(fixture.state("sess-1").revision).toBe(4));
    expect(isArranging(fixture.state("sess-1"))).toBe(false);
    expect(fixture.state("sess-1").queue_items[0]?.text).toBe("after blur");

    // Start editing again, then unmount while editing -> transient hold must release cleanly.
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    await waitFor(() => expect(isArranging(fixture.state("sess-1"))).toBe(true));
    unmount();
    await waitFor(() => expect(isArranging(fixture.state("sess-1"))).toBe(false));
  });

  it("reports explicit error, keeps hold active on failed edit (never releasing stale original), and allows recovery", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("sess-1"));
    const initial: QueueDraft = {
      revision: 1,
      hold: false,
      sending: false,
      queue_items: [makeItem("item-1", "original")],
    };
    appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch, initial);
    const fixture = createStatefulQueueFixture({ "sess-1": initial });
    let failOnce = true;
    fixture.setFailNextUpdate((_sid, body) => {
      if (body.op === "update" && failOnce) {
        failOnce = false;
        return new LycaonApiError("Revision conflict", 409, "queue_revision_conflict");
      }
      return null;
    });
    setLycaonClientForTest(fixture.client);
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const [sessionId] = createSignal("sess-1");
    render(() => {
      const controller = createQueueController({ appStore, sessionId });
      return (
        <QueuePopover
          items={appStore.state.queueDraft?.queue_items ?? []}
          running
          paused={appStore.state.queueDraft?.hold ?? false}
          sending={false}
          arranging={controller.arranging()}
          onBeginArrange={controller.beginArrange}
          onEndArrange={controller.endArrange}
          onSetPaused={controller.setPaused}
          onFireNow={controller.fireNow}
          onRemove={controller.remove}
          onUpdate={controller.update}
          unsavedText={controller.unsavedText}
          onDraftText={controller.setDraftText}
          onDiscardDraft={controller.discardDraft}
          onReorder={controller.reorder}
          onLink={controller.link}
          onUnlink={controller.unlink}
          onSend={controller.send}
          onCancelSend={controller.cancelSend}
          sendWaitingOnApproval={false}
        />
      );
    });

    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input.value = "failed edit";
    fireEvent.input(input);
    flush(() => fireEvent.keyDown(input, { key: "Enter" }));

    // Explicit error surfaced, no silent retry on conflict, and hold stays true so stale original is NOT sent!
    await waitFor(() => expect([...notices.index().values()].flat().length).toBe(1));
    expect(fixture.calls.filter((c) => c.body.op === "update")).toHaveLength(1);
    expect(fixture.calls.filter((c) => c.body.op === "hold" && c.body.hold === false)).toHaveLength(0);
    expect(isArranging(fixture.state("sess-1"))).toBe(true);
    expect(fixture.state("sess-1").queue_items[0]?.text).toBe("original");

    // User can recover by editing again and saving cleanly, and the transient hold releases.
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const retryInput = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    retryInput.value = "recovered edit";
    fireEvent.input(retryInput);
    flush(() => fireEvent.keyDown(retryInput, { key: "Enter" }));
    await waitFor(() => expect(fixture.state("sess-1").queue_items[0]?.text).toBe("recovered edit"));
    await waitFor(() => expect(isArranging(fixture.state("sess-1"))).toBe(false));
  });

  it("releases transient hold on Escape after a failed save while preserving an intentional pause", async () => {
    for (const initialPaused of [false, true]) {
      const appStore = createAppStore();
      appStore.actions.setCurrentSession(makeSession("sess-1"));
      const initial: QueueDraft = {
        revision: 1,
        hold: initialPaused,
        sending: false,
        queue_items: [makeItem("item-1", "original")],
      };
      appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch, initial);
      const fixture = createStatefulQueueFixture({ "sess-1": initial });
      fixture.setFailNextUpdate((_sid, body) =>
        body.op === "update"
          ? new LycaonApiError("Revision conflict", 409, "queue_revision_conflict")
          : null,
      );
      setLycaonClientForTest(fixture.client);
      const notices = createNoticeStore();
      registerNoticePublisher(notices);

      const [sessionId] = createSignal("sess-1");
      const { unmount } = render(() => {
        const controller = createQueueController({ appStore, sessionId });
        return (
          <QueuePopover
            items={appStore.state.queueDraft?.queue_items ?? []}
            running
            paused={appStore.state.queueDraft?.hold ?? false}
            sending={false}
            arranging={controller.arranging()}
            onBeginArrange={controller.beginArrange}
            onEndArrange={controller.endArrange}
            onSetPaused={controller.setPaused}
            onFireNow={controller.fireNow}
            onRemove={controller.remove}
            onUpdate={controller.update}
            unsavedText={controller.unsavedText}
            onDraftText={controller.setDraftText}
            onDiscardDraft={controller.discardDraft}
            onReorder={controller.reorder}
            onLink={controller.link}
            onUnlink={controller.unlink}
            onSend={controller.send}
            onCancelSend={controller.cancelSend}
            sendWaitingOnApproval={false}
          />
        );
      });

      flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
      const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
      input.value = "failed edit";
      fireEvent.input(input);
      flush(() => fireEvent.keyDown(input, { key: "Enter" }));

      await waitFor(() => expect([...notices.index().values()].flat().length).toBe(1));
      expect(isArranging(fixture.state("sess-1"))).toBe(true);
      expect(screen.getByTestId("queue-edit-input")).toBeTruthy();

      flush(() => fireEvent.keyDown(screen.getByTestId("queue-edit-input"), { key: "Escape" }));
      expect(screen.queryByTestId("queue-edit-input")).toBeNull();
      await waitFor(() => expect(isArranging(fixture.state("sess-1"))).toBe(false));
      expect(fixture.state("sess-1").hold).toBe(initialPaused);
      unmount();
    }
  });

  it("preserves intentional pause during arrange and isolates session changes with independent progress", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("sess-1"));
    const draft1: QueueDraft = {
      revision: 10,
      hold: false,
      sending: false,
      queue_items: [makeItem("item-1", "s1 text")],
    };
    const draft2: QueueDraft = {
      revision: 50,
      hold: false,
      sending: false,
      queue_items: [makeItem("item-2", "s2 text")],
    };
    appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch, draft1);
    const fixture = createStatefulQueueFixture({ "sess-1": draft1, "sess-2": draft2 }, { manualGate: true });
    setLycaonClientForTest(fixture.client);

    const [sessionId, setSessionId] = createSignal("sess-1");
    let controller!: ReturnType<typeof createQueueController>;
    render(() => {
      controller = createQueueController({ appStore, sessionId });
      return <div />;
    });

    // 1. Start arrange on sess-1 (hold: true queued at rev 10, still in flight).
    flush(() => controller.beginArrange());
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.sessionId).toBe("sess-1");
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(true, 10));

    // 2. Switch active session to sess-2 (rev 50) while sess-1's hold is STILL in flight!
    appStore.actions.setCurrentSession(makeSession("sess-2"));
    appStore.actions.setQueueDraft("sess-2", appStore.state.sessionViewEpoch, draft2);
    flush(() => setSessionId("sess-2"));

    // 3. sess-2 mutation progresses independently without waiting for sess-1!
    void flush(() => controller.update("item-2", "s2 updated"));
    await waitFor(() => expect(fixture.pending).toHaveLength(2));
    expect(fixture.pending[1]!.sessionId).toBe("sess-2");
    expect(fixture.pending[1]!.body).toEqual({
      op: "update", item_ids: ["item-2"], text: "s2 updated", expected_revision: 50,
    });
    fixture.pending[1]!.resolve();
    await waitFor(() => expect(fixture.state("sess-2").queue_items[0]?.text).toBe("s2 updated"));

    // 4. End arrange (for sess-1) -> releases sess-1 using sess-1's rev 11, NEVER sess-2's rev 51!
    flush(() => controller.endArrange());
    fixture.pending[0]!.resolve(); // resolves sess-1 hold: true (10 -> 11)
    await waitFor(() => expect(fixture.calls.filter((c) => c.sessionId === "sess-1")).toHaveLength(2));
    const sess1Release = fixture.calls.filter((c) => c.sessionId === "sess-1")[1]!;
    expect(sess1Release.body).toEqual(arrangeHold(false, 11));
    fixture.pending[fixture.pending.length - 1]!.resolve();
    await waitFor(() => expect(isArranging(fixture.state("sess-1"))).toBe(false));

    // 5. Competing intentional pause during arrange on sess-2 must NOT be released by endArrange.
    flush(() => controller.beginArrange());
    flush(() => void controller.setPaused(true));
    flush(() => controller.endArrange());
    await waitFor(() => {
      for (const request of fixture.pending.splice(0)) request.resolve();
      expect(fixture.calls.filter((c) => c.sessionId === "sess-2" && c.body.transient && c.body.hold === false)).toHaveLength(1);
      expect(isArranging(fixture.state("sess-2"))).toBe(false);
    });
    expect(fixture.state("sess-2").hold).toBe(true);
    expect(fixture.calls.filter((c) => c.sessionId === "sess-2" && c.body.op === "hold" && c.body.hold === false && !c.body.transient)).toHaveLength(0);
  });

  it("refuses a queued edit based on a stale revision, keeps the external pause, then recovers", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("sess-1"));
    const staleLocal: QueueDraft = {
      revision: 1,
      hold: false,
      sending: false,
      queue_items: [makeItem("item-1", "original")],
    };
    const serverCompeting: QueueDraft = {
      revision: 2,
      hold: true,
      sending: false,
      queue_items: [makeItem("item-1", "original")],
    };
    appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch, staleLocal);
    const fixture = createStatefulQueueFixture({ "sess-1": serverCompeting }, { manualGate: true });
    setLycaonClientForTest(fixture.client);
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const [sessionId] = createSignal("sess-1");
    render(() => {
      const controller = createQueueController({ appStore, sessionId });
      return (
        <QueuePopover
          items={appStore.state.queueDraft?.queue_items ?? []}
          running
          paused={appStore.state.queueDraft?.hold ?? false}
          sending={false}
          arranging={controller.arranging()}
          onBeginArrange={controller.beginArrange}
          onEndArrange={controller.endArrange}
          onSetPaused={controller.setPaused}
          onFireNow={controller.fireNow}
          onRemove={controller.remove}
          onUpdate={controller.update}
          unsavedText={controller.unsavedText}
          onDraftText={controller.setDraftText}
          onDiscardDraft={controller.discardDraft}
          onReorder={controller.reorder}
          onLink={controller.link}
          onUnlink={controller.unlink}
          onSend={controller.send}
          onCancelSend={controller.cancelSend}
          sendWaitingOnApproval={false}
        />
      );
    });

    // Click edit with stale local rev 1 -> queues hold: true (expected_revision: 1).
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(true, 1));

    // Fast Enter before initial hold settles -> queues update + release behind initial hold.
    const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input.value = "stale-race edit";
    fireEvent.input(input);
    flush(() => fireEvent.keyDown(input, { key: "Enter" }));
    expect(fixture.pending).toHaveLength(1);

    // The arranging hold needs no revision; the edit behind it was based on revision 1 and conflicts.
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual({
      op: "update", item_ids: ["item-1"], text: "stale-race edit", expected_revision: 1,
    });
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect([...notices.index().values()].flat().length).toBe(1));
    await waitFor(() => expect(appStore.state.queueDraft?.revision).toBe(3));

    // The refused edit is neither repeated nor followed by a release.
    expect(fixture.pending).toHaveLength(0);
    expect(fixture.calls.filter((c) => c.body.op === "hold" && c.body.hold === false)).toHaveLength(0);
    expect(isArranging(fixture.state("sess-1"))).toBe(true);
    expect(fixture.state("sess-1").hold).toBe(true);
    expect(fixture.state("sess-1").queue_items[0]?.text).toBe("original");

    // Recovery: edit again against refreshed rev 3 (externally paused) -> saves cleanly and preserves external pause.
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const retryInput = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    retryInput.value = "recovered after conflict";
    fireEvent.input(retryInput);
    flush(() => fireEvent.keyDown(retryInput, { key: "Enter" }));

    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual({
      op: "update", item_ids: ["item-1"], text: "recovered after conflict", expected_revision: 3,
    });
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(false, 4));
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(isArranging(fixture.state("sess-1"))).toBe(false));
    expect(fixture.state("sess-1").queue_items[0]?.text).toBe("recovered after conflict");
    expect(fixture.state("sess-1").hold).toBe(true);
  });

  it("re-acquires transient hold on back-to-back edit cycles before the previous release resolves", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("sess-1"));
    const initial: QueueDraft = {
      revision: 1,
      hold: false,
      sending: false,
      queue_items: [makeItem("item-1", "initial")],
    };
    appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch, initial);
    const fixture = createStatefulQueueFixture({ "sess-1": initial }, { manualGate: true });
    setLycaonClientForTest(fixture.client);

    const [sessionId] = createSignal("sess-1");
    render(() => {
      const controller = createQueueController({ appStore, sessionId });
      return (
        <QueuePopover
          items={appStore.state.queueDraft?.queue_items ?? []}
          running
          paused={appStore.state.queueDraft?.hold ?? false}
          sending={false}
          arranging={controller.arranging()}
          onBeginArrange={controller.beginArrange}
          onEndArrange={controller.endArrange}
          onSetPaused={controller.setPaused}
          onFireNow={controller.fireNow}
          onRemove={controller.remove}
          onUpdate={controller.update}
          unsavedText={controller.unsavedText}
          onDraftText={controller.setDraftText}
          onDiscardDraft={controller.discardDraft}
          onReorder={controller.reorder}
          onLink={controller.link}
          onUnlink={controller.unlink}
          onSend={controller.send}
          onCancelSend={controller.cancelSend}
          sendWaitingOnApproval={false}
        />
      );
    });

    // Cycle 1: acquire hold (1 -> 2), save "first" (2 -> 3), leave release hold: false (3 -> 4) in flight.
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(isArranging(appStore.state.queueDraft)).toBe(true));

    const firstInput = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    firstInput.value = "first";
    fireEvent.input(firstInput);
    flush(() => fireEvent.keyDown(firstInput, { key: "Enter" }));
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual({
      op: "update", item_ids: ["item-1"], text: "first", expected_revision: 2,
    });
    fixture.pending.shift()!.resolve();

    // Cycle 1's release hold: false is now in flight while appStore.queueDraft.hold is still true.
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(false, 3));
    expect(isArranging(appStore.state.queueDraft)).toBe(true);

    // Cycle 2 starts BEFORE Cycle 1's release resolves: must NOT treat Cycle 1's transient hold as intentional!
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    // Resolve Cycle 1's hold: false (3 -> 4) -> Cycle 2's hold: true (4 -> 5) must run immediately behind it.
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(true, 4));
    fixture.pending.shift()!.resolve();
    await waitFor(() => expect(isArranging(fixture.state("sess-1"))).toBe(true));

    // Finish Cycle 2: save "second" (5 -> 6) and release hold: false (6 -> 7).
    const secondInput = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    secondInput.value = "second";
    fireEvent.input(secondInput);
    flush(() => fireEvent.keyDown(secondInput, { key: "Enter" }));
    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual({
      op: "update", item_ids: ["item-1"], text: "second", expected_revision: 5,
    });
    fixture.pending.shift()!.resolve();

    await waitFor(() => expect(fixture.pending).toHaveLength(1));
    expect(fixture.pending[0]!.body).toEqual(arrangeHold(false, 6));
    fixture.pending.shift()!.resolve();

    await waitFor(() => expect(fixture.state("sess-1").revision).toBe(7));
    expect(isArranging(fixture.state("sess-1"))).toBe(false);
    expect(fixture.state("sess-1").queue_items[0]?.text).toBe("second");
  });
});
