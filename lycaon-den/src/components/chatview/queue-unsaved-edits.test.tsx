import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { QueueDraft, QueueItem, QueueMutateRequest } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { createAppStore } from "../../store/app-state.ts";
import { at } from "../../test/at.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { QueuePopover } from "./QueuePopover.tsx";
import { createQueueController } from "./queue-controller.ts";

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

type DeferredUpdate = {
  body: QueueMutateRequest;
  resolve: () => void;
  failConflict: () => void;
};

function makeStatefulHost(initialItems: QueueItem[]) {
  let items = initialItems.map((entry) => ({ ...entry }));
  let revision = 1;
  let paused = false;
  const arrangingClients = new Set<string>();
  const deferredUpdates: DeferredUpdate[] = [];
  const sentTexts: string[] = [];
  let holdFirstUpdate = false;
  let holdAllUpdates = false;
  let holdFirstRemove = false;
  let holdFirstSend = false;
  let failNextTransientHold = false;

  const snapshot = (): QueueDraft => ({
    queue_items: items.map((entry) => ({ ...entry })),
    hold: paused || arrangingClients.size > 0,
    arranging_clients: [...arrangingClients].sort(),
    sending: false,
    revision,
  });

  const applyUpdate = (body: QueueMutateRequest): QueueDraft => {
    if (body.expected_revision !== revision) {
      throw new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
    }
    if (body.op === "update" && body.item_ids?.[0] && body.text !== undefined) {
      items = items.map((entry) =>
        entry.id === body.item_ids?.[0] ? { ...entry, text: body.text! } : entry,
      );
      revision += 1;
    } else if (body.op === "remove" && body.item_ids?.[0]) {
      const before = items.length;
      items = items.filter((entry) => entry.id !== body.item_ids?.[0]);
      if (items.length === before) {
        throw new LycaonApiError("item already removed", 404, API_ERROR_CODE.QUEUE_REVISION_CONFLICT);
      }
      revision += 1;
    } else if (body.op === "send") {
      const head = items.shift();
      if (head) sentTexts.push(head.text);
      paused = false;
      arrangingClients.clear();
      revision += 1;
    } else if (body.op === "fire_now" && body.item_ids?.[0]) {
      const fired = items.find((entry) => entry.id === body.item_ids?.[0]);
      sentTexts.push(fired?.text ?? "");
      revision += 1;
    } else if (body.op === "hold") {
      paused = Boolean(body.hold);
      if (!paused) arrangingClients.clear();
      revision += 1;
    }
    return snapshot();
  };

  const client = stubClient({
    getSessionQueue: vi.fn(async (): Promise<QueueDraft> => snapshot()),
    updateSessionQueue: vi.fn(async (_sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
      if (body.op === "hold" && body.transient) {
        if (failNextTransientHold) {
          failNextTransientHold = false;
          throw new Error("host unreachable");
        }
        if (!body.client_id) {
          throw new Error("transient hold requires client_id");
        }
        if (body.hold) arrangingClients.add(body.client_id);
        else arrangingClients.delete(body.client_id);
        revision += 1;
        return snapshot();
      }
      if ((body.op === "update" && (holdFirstUpdate || holdAllUpdates)) || (body.op === "remove" && holdFirstRemove) || (body.op === "send" && holdFirstSend)) {
        if (body.op === "update" && holdFirstUpdate) holdFirstUpdate = false;
        if (body.op === "remove") holdFirstRemove = false;
        if (body.op === "send") holdFirstSend = false;
        return await new Promise<QueueDraft>((resolve, reject) => {
          deferredUpdates.push({
            body,
            resolve: () => {
              try {
                resolve(applyUpdate(body));
              } catch (err) {
                reject(err instanceof Error ? err : new Error(String(err)));
              }
            },
            failConflict: () => {
              revision += 1;
              reject(new LycaonApiError("stale revision", 409, API_ERROR_CODE.QUEUE_REVISION_CONFLICT));
            },
          });
        });
      }
      return applyUpdate(body);
    }),
  });

  return {
    client,
    deferNextUpdate: () => {
      holdFirstUpdate = true;
    },
    deferAllUpdates: () => {
      holdAllUpdates = true;
    },
    deferNextRemove: () => {
      holdFirstRemove = true;
    },
    deferNextSend: () => {
      holdFirstSend = true;
    },
    failNextHold: () => {
      failNextTransientHold = true;
    },
    /** Simulates a host restart with the same durable rows and stored hold state. */
    restartHost: () => {
      revision += 1;
      return snapshot();
    },
    /** Simulates a second window resuming the queue on the host (clears all holds). */
    secondWindowEndHold: () => {
      arrangingClients.clear();
      paused = false;
      revision += 1;
      return snapshot();
    },
    deferredUpdates,
    sentTexts,
    storedText: (id: string) => items.find((entry) => entry.id === id)?.text,
    isHeld: () => paused || arrangingClients.size > 0,
    /** Simulates what the host takes when the current turn ends. */
    takeNextTurn: () => (paused || arrangingClients.size > 0 ? null : items[0]?.text ?? null),
    snapshot,
  };
}

function mountChatQueue(appStore: ReturnType<typeof createAppStore>, chatId: string) {
  const [sessionId] = createSignal(chatId);
  return render(() => {
    const queue = createQueueController({ appStore, sessionId });
    return (
      <QueuePopover
        items={appStore.state.queueDraft?.queue_items ?? []}
        running
        paused={appStore.state.queueDraft?.hold ?? false}
        sending={appStore.state.queueDraft?.sending ?? false}
        arranging={queue.arranging()}
        unsavedText={(id) => queue.unsavedText(id)}
        onDraftText={(id, text, savedText) => queue.setDraftText(id, text, savedText)}
        onDiscardDraft={(id) => queue.discardDraft(id)}
        onBeginArrange={() => queue.beginArrange()}
        onEndArrange={() => queue.endArrange()}
        onSetPaused={(p) => queue.setPaused(p)}
        onFireNow={(id) => queue.fireNow(id)}
        onRemove={(id) => queue.remove(id)}
        onUpdate={(id, text) => queue.update(id, text)}
        onReorder={(ids) => queue.reorder(ids)}
        onLink={(ids) => queue.link(ids)}
        onUnlink={(ids) => queue.unlink(ids)}
        onSend={() => queue.send()}
        onCancelSend={() => queue.cancelSend()}
        sendWaitingOnApproval={false}
      />
    );
  });
}

const initialItems = (): QueueItem[] => [
  { id: "a", submitted_by: "u1", text: "A0", created_at: "2026-01-01T00:00:00Z" },
  { id: "b", submitted_by: "u1", text: "B0", created_at: "2026-01-01T00:00:01Z" },
];

describe("QueuePopover unsaved edits outlive the editor and card", () => {
  it("saves newer text typed after Enter when switching to B and the first save resolves late", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    // Edit A -> Enter ("A1") -> type on ("A2") while first save is in flight -> click B.
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "A1";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();
    expect(host.deferredUpdates).toHaveLength(1);

    inputA.value = "A2";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.blur(inputA));
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 1)));
    await flushPromises();

    // First save resolves late; second save ("A2") follows on the chain.
    at(host.deferredUpdates, 0).resolve();
    await flushPromises();
    await flushPromises();

    expect(host.storedText("a")).toBe("A2");
    expect(host.isHeld()).toBe(true); // B is still open.

    // Close B unchanged -> hold releases, next turn takes "A2".
    const inputB = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    flush(() => fireEvent.keyDown(inputB, { key: "Escape" }));
    await flushPromises();

    expect(host.storedText("a")).toBe("A2");
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("A2");
    view.unmount();
  });

  it("keeps newer text and holds the queue when switching to B and the first save fails", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "A1";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();

    inputA.value = "A2";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.blur(inputA));
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 1)));
    await flushPromises();

    // First save fails with conflict; B closes unchanged.
    at(host.deferredUpdates, 0).failConflict();
    await flushPromises();
    const inputB = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    flush(() => fireEvent.keyDown(inputB, { key: "Escape" }));
    await flushPromises();

    // Host still has A0, row A shows unsaved A2, queue stays held, next turn takes nothing.
    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();
    expect(at(screen.getAllByTestId("queue-item"), 0).textContent).toContain("A2");
    view.unmount();
  });

  it("keeps the queue held and restores unsaved text when leaving after a conflict and returning", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const firstView = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "A-unsaved";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();

    at(host.deferredUpdates, 0).failConflict();
    await flushPromises();

    // Switch away from chat-a after the conflict.
    appStore.actions.setCurrentSession(makeSession("chat-b"));
    firstView.unmount();
    await flushPromises();

    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    // Return to chat-a: queue is paused, unsaved text is still there.
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());
    const returnedView = mountChatQueue(appStore, "chat-a");

    expect(screen.getByTestId("queue-status").textContent).toBe("Paused");
    expect(at(screen.getAllByTestId("queue-item"), 0).textContent).toContain("A-unsaved");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    // Escape explicitly gives up the unsaved edit and releases the hold.
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const reopened = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    expect(reopened.value).toBe("A-unsaved");
    flush(() => fireEvent.keyDown(reopened, { key: "Escape" }));
    await flushPromises();

    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("A0");
    returnedView.unmount();
  });

  it("keeps the queue held and restores unsaved text when leaving before a conflict arrives", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const firstView = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "A-in-flight";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();

    // Switch away BEFORE the conflict arrives.
    appStore.actions.setCurrentSession(makeSession("chat-b"));
    firstView.unmount();
    await flushPromises();

    at(host.deferredUpdates, 0).failConflict();
    await flushPromises();

    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    // Come back to chat-a.
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());
    const returnedView = mountChatQueue(appStore, "chat-a");

    expect(screen.getByTestId("queue-status").textContent).toBe("Paused");
    expect(at(screen.getAllByTestId("queue-item"), 0).textContent).toContain("A-in-flight");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();
    returnedView.unmount();
  });

  it("releases the hold when leaving with an open, unchanged editor", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const firstView = mountChatQueue(appStore, "chat-a");
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    expect(host.isHeld()).toBe(true);

    appStore.actions.setCurrentSession(makeSession("chat-b"));
    firstView.unmount();
    await flushPromises();

    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("A0");
  });

  it("flushes unsaved draft before send, and blocks send without losing the draft if saving conflicts", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const firstView = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "A-new";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();
    at(host.deferredUpdates, 0).failConflict();
    await flushPromises();

    // Leave and return so the editor is closed while "A-new" is still unsaved.
    appStore.actions.setCurrentSession(makeSession("chat-b"));
    firstView.unmount();
    await flushPromises();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());
    const returnedView = mountChatQueue(appStore, "chat-a");

    // 1. Clicking Send when the flush conflicts must NOT send stale A0 and must keep A-new.
    host.deferNextUpdate();
    flush(() => fireEvent.click(screen.getByTestId("queue-send")));
    await flushPromises();
    at(host.deferredUpdates, 1).failConflict();
    await flushPromises();
    expect(host.sentTexts).toEqual([]);
    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(true);
    expect(at(screen.getAllByTestId("queue-item"), 0).textContent).toContain("A-new");

    // 2. Clicking Send again when the flush succeeds saves A-new first, then sends A-new.
    flush(() => fireEvent.click(screen.getByTestId("queue-send")));
    await flushPromises();
    await flushPromises();
    expect(host.sentTexts).toEqual(["A-new"]);
    returnedView.unmount();
  });

  it("flushes unsaved draft before fireNow and setPaused(false), and removes empty draft instead of firing stale text", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const firstView = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    // Leave an unsaved edit on B ("B-new") after a conflict.
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 1)));
    await flushPromises();
    const inputB = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputB.value = "B-new";
    flush(() => fireEvent.input(inputB));
    flush(() => fireEvent.keyDown(inputB, { key: "Enter" }));
    await flushPromises();
    at(host.deferredUpdates, 0).failConflict();
    await flushPromises();

    appStore.actions.setCurrentSession(makeSession("chat-b"));
    firstView.unmount();
    await flushPromises();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());
    const returnedView = mountChatQueue(appStore, "chat-a");

    // Clicking Move to the front (fireNow) flushes B-new first, then fires B-new.
    flush(() => fireEvent.click(screen.getByTestId("queue-fire-now")));
    await flushPromises();
    await flushPromises();
    expect(host.storedText("b")).toBe("B-new");
    expect(host.sentTexts).toEqual(["B-new"]);

    // Now leave an unsaved edit on A ("A-resumed") and click Resume (setPaused(false)).
    host.deferNextUpdate();
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "A-resumed";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();
    at(host.deferredUpdates, 1).failConflict();
    await flushPromises();
    returnedView.unmount();

    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());
    const thirdView = mountChatQueue(appStore, "chat-a");
    flush(() => fireEvent.click(screen.getByTestId("queue-pause")));
    await flushPromises();
    await flushPromises();
    expect(host.storedText("a")).toBe("A-resumed");
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("A-resumed");

    // Empty-trimmed draft on B removes B instead of firing stale text.
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 1)));
    await flushPromises();
    const editB = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    editB.value = "   ";
    flush(() => fireEvent.input(editB));
    thirdView.unmount();

    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());
    const fourthView = mountChatQueue(appStore, "chat-a");
    flush(() => fireEvent.click(screen.getByTestId("queue-fire-now")));
    await flushPromises();
    await flushPromises();
    expect(host.storedText("b")).toBeUndefined();
    expect(host.sentTexts).toEqual(["B-new"]);
    fourthView.unmount();
  });

  it("saves A after A -> B (in flight) -> A and clicking another row, so next turn takes A", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "B-temp";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();

    // Change back to A0 while B-temp is still in flight, then click row B.
    inputA.value = "A0";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 1)));
    await flushPromises();

    // B-temp resolves first, then the follow-up save restores A0.
    at(host.deferredUpdates, 0).resolve();
    await flushPromises();
    await flushPromises();

    // Close row B's unchanged editor; next turn must take A0 (not B-temp).
    flush(() => fireEvent.keyDown(screen.getByTestId("queue-edit-input"), { key: "Escape" }));
    await flushPromises();
    await flushPromises();

    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("A0");
    view.unmount();
  });

  it("keeps A0 unsaved and queue held after A -> B (in flight) -> A and leaving the chat", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const firstView = mountChatQueue(appStore, "chat-a");
    host.deferNextUpdate();

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "B-temp";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.keyDown(inputA, { key: "Enter" }));
    await flushPromises();

    // Type A0 back while B-temp is in flight, then leave the chat.
    inputA.value = "A0";
    flush(() => fireEvent.input(inputA));
    appStore.actions.setCurrentSession(makeSession("chat-b"));
    firstView.unmount();
    await flushPromises();

    // B-temp resolves on the host, but desired is A0 so the queue stays held.
    at(host.deferredUpdates, 0).resolve();
    await flushPromises();
    expect(host.storedText("a")).toBe("B-temp");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    // Return to chat-a: A0 is shown; resuming flushes A0 so next turn takes A0.
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());
    const returnedView = mountChatQueue(appStore, "chat-a");
    expect(at(screen.getAllByTestId("queue-item"), 0).textContent).toContain("A0");

    flush(() => fireEvent.click(screen.getByTestId("queue-pause")));
    await flushPromises();
    await flushPromises();
    expect(host.storedText("a")).toBe("A0");
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("A0");
    returnedView.unmount();
  });

  it("resumes cleanly after emptying a row while its removal is still in flight", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-a");
    // Explicitly pause first so Resume button is shown.
    flush(() => fireEvent.click(screen.getByTestId("queue-pause")));
    await flushPromises();
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    host.deferNextRemove();
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "";
    flush(() => fireEvent.input(inputA));
    flush(() => fireEvent.blur(inputA));
    await flushPromises();

    // Click Resume while the removal is still in flight; must not send a duplicate removal.
    flush(() => fireEvent.click(screen.getByTestId("queue-pause")));
    await flushPromises();

    at(host.deferredUpdates, 0).resolve();
    await flushPromises();
    await flushPromises();

    expect(host.storedText("a")).toBeUndefined();
    expect(host.storedText("b")).toBe("B0");
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("B0");
    view.unmount();
  });

  it("retries a failed arrange hold on reconnect or next edit so old text does not go out at turn end", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = null;
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("disconnected");
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-a");

    // Open editor while disconnected: first hold fails / is not confirmed.
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    expect(host.isHeld()).toBe(false);

    // Reconnect while still editing: hold is requested automatically without a timer.
    activeClient = host.client;
    appStore.actions.setSidecarStatus("connected");
    await flushPromises();
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();
    view.unmount();
    await flushPromises();

    // Also verify a transient hold error retries on the next keystroke.
    const host2 = makeStatefulHost(initialItems());
    activeClient = host2.client;
    host2.failNextHold();
    const appStore2 = createAppStore();
    appStore2.actions.setSidecarStatus("connected");
    appStore2.actions.setCurrentSession(makeSession("chat-b"));
    appStore2.actions.setQueueDraft("chat-b", appStore2.state.sessionViewEpoch, host2.snapshot());
    const view2 = mountChatQueue(appStore2, "chat-b");

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    expect(host2.isHeld()).toBe(false);

    const input2 = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input2.value = "A-edited";
    flush(() => fireEvent.input(input2));
    await flushPromises();
    expect(host2.isHeld()).toBe(true);
    expect(host2.takeNextTurn()).toBeNull();

    view2.unmount();
  });

  it("keeps edits typed into another row while Send is in flight, both in-chat and after switching chats", async () => {
    // 1. In-chat: Send (deferred), open B and type B-new, Send resolves -> B-new survives and queue stays held.
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-a");
    host.deferNextSend();
    flush(() => fireEvent.click(screen.getByTestId("queue-send")));
    await flushPromises();

    // Open B and type B-new while Send is still in flight.
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 1)));
    await flushPromises();
    const inputB = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputB.value = "B-new";
    flush(() => fireEvent.input(inputB));
    await flushPromises();

    // Send resolves (A0 consumed, B0 still on host); B-new must NOT be wiped and queue must stay held.
    at(host.deferredUpdates, 0).resolve();
    await flushPromises();
    await flushPromises();
    expect(host.sentTexts).toEqual(["A0"]);
    expect(host.storedText("b")).toBe("B0");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();
    view.unmount();

    // 2. Switching chat and returning while Send resolves.
    const host2 = makeStatefulHost(initialItems());
    activeClient = host2.client;
    const appStore2 = createAppStore();
    appStore2.actions.setSidecarStatus("connected");
    appStore2.actions.setCurrentSession(makeSession("chat-a"));
    appStore2.actions.setQueueDraft("chat-a", appStore2.state.sessionViewEpoch, host2.snapshot());

    const firstView = mountChatQueue(appStore2, "chat-a");
    host2.deferNextSend();
    flush(() => fireEvent.click(screen.getByTestId("queue-send")));
    await flushPromises();

    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 1)));
    await flushPromises();
    const inputB2 = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputB2.value = "B-across-switch";
    flush(() => fireEvent.input(inputB2));

    // Switch to chat-b before Send resolves.
    appStore2.actions.setCurrentSession(makeSession("chat-b"));
    firstView.unmount();
    await flushPromises();

    at(host2.deferredUpdates, 0).resolve();
    await flushPromises();
    await flushPromises();
    expect(host2.isHeld()).toBe(true);
    expect(host2.takeNextTurn()).toBeNull();

    // Return to chat-a: B-across-switch is still displayed; resuming sends B-across-switch.
    appStore2.actions.setCurrentSession(makeSession("chat-a"));
    appStore2.actions.setQueueDraft("chat-a", appStore2.state.sessionViewEpoch, host2.snapshot());
    const returnedView = mountChatQueue(appStore2, "chat-a");
    expect(at(screen.getAllByTestId("queue-item"), 0).textContent).toContain("B-across-switch");
    flush(() => fireEvent.click(screen.getByTestId("queue-pause")));
    await flushPromises();
    await flushPromises();
    expect(host2.takeNextTurn()).toBe("B-across-switch");
    returnedView.unmount();
  });

  it("re-requests arrange hold after a host restart (with and without typing) or when a second window ends the hold", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-a");
    flush(() => fireEvent.click(at(screen.getAllByTestId("queue-edit"), 0)));
    await flushPromises();
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "A-unsaved";
    flush(() => fireEvent.input(inputA));
    await flushPromises();
    expect(host.isHeld()).toBe(true);

    // 1. Host restarts with same stored rows and stored arranging hold -> stays held without typing.
    const restarted = host.restartHost();
    expect(host.isHeld()).toBe(true);
    flush(() => appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, restarted));
    await flushPromises();
    await flushPromises();
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    // 2. Host restarts while offline, draft arrives, then connection returns and user types on -> stays held.
    activeClient = null;
    const restarted2 = host.restartHost();
    flush(() => appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, restarted2));
    await flushPromises();
    expect(host.isHeld()).toBe(true);
    activeClient = host.client;
    const inputA2 = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA2.value = "A-unsaved-2";
    flush(() => fireEvent.input(inputA2));
    await flushPromises();
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    // 3. A second window ends the hold -> updated draft arrives -> Den re-holds immediately.
    const ended = host.secondWindowEndHold();
    expect(host.isHeld()).toBe(false);
    flush(() => appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, ended));
    await flushPromises();
    await flushPromises();
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    view.unmount();
    await flushPromises();
  });

  it("keeps the latest B edit when B -> A -> B runs with answers held back and the third B fails", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    appStore.actions.setCurrentSession(makeSession("chat-bab"));
    appStore.actions.setQueueDraft("chat-bab", appStore.state.sessionViewEpoch, host.snapshot());

    const [sessionId] = createSignal("chat-bab");
    let ctrl!: ReturnType<typeof createQueueController>;
    const view = render(() => {
      ctrl = createQueueController({ appStore, sessionId });
      return null;
    });
    await flushPromises();

    // Hold back every update answer so B (1st), A (2nd), and B (3rd) are all queued in order.
    host.deferAllUpdates();
    const p1 = ctrl.update("a", "B");
    const p2 = ctrl.update("a", "A");
    const p3 = ctrl.update("a", "B");
    await flushPromises();

    // 1st B resolves -> must NOT clear the 3rd B's in-flight/desired record.
    expect(host.deferredUpdates.length).toBe(1);
    at(host.deferredUpdates, 0).resolve();
    await p1;
    await flushPromises();

    // 2nd A resolves -> host now holds "A", while 3rd B is still in flight.
    expect(host.deferredUpdates.length).toBe(2);
    at(host.deferredUpdates, 1).resolve();
    await p2;
    await flushPromises();
    expect(host.storedText("a")).toBe("A");

    // 3rd B is refused -> "B" must still be kept as unsaved text and the queue must stay held.
    expect(host.deferredUpdates.length).toBe(3);
    at(host.deferredUpdates, 2).failConflict();
    await p3;
    await flushPromises();

    expect(ctrl.unsavedText("a")).toBe("B");
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    view.unmount();
    await flushPromises();
  });

  it("does not release another window's arranging hold when this window is idle", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    appStore.actions.setCurrentSession(makeSession("chat-idle"));
    appStore.actions.setQueueDraft("chat-idle", appStore.state.sessionViewEpoch, host.snapshot());

    const view = mountChatQueue(appStore, "chat-idle");
    await flushPromises();

    // Window 2 starts arranging on the host; its updated draft arrives in idle Window 1.
    const heldByOther = await host.client.updateSessionQueue("chat-idle", {
      op: "hold",
      hold: true,
      transient: true,
      client_id: "window:other",
      expected_revision: 1,
    });
    expect(host.isHeld()).toBe(true);
    flush(() => appStore.actions.setQueueDraft("chat-idle", appStore.state.sessionViewEpoch, heldByOther));
    await flushPromises();
    await flushPromises();

    // Idle Window 1 must NOT release Window 2's arranging hold.
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    view.unmount();
    await flushPromises();
  });

  it("never lets a turn take an older text than the user last saw across random action sequences", async () => {
    // Deterministic LCG across 3 seeds × 30 operations: type, save, remove, send, cancel, pause, restart.
    for (const seed0 of [17, 42, 99]) {
      let seed = seed0;
      const nextRand = () => {
        seed = (seed * 1664525 + 1013904223) >>> 0;
        return seed;
      };
      const host = makeStatefulHost(initialItems());
      activeClient = host.client;
      const appStore = createAppStore();
      appStore.actions.setSidecarStatus("connected");
      appStore.actions.setCurrentSession(makeSession("chat-r"));
      appStore.actions.setQueueDraft("chat-r", appStore.state.sessionViewEpoch, host.snapshot());

      const [sessionId] = createSignal("chat-r");
      let ctrl!: ReturnType<typeof createQueueController>;
      const view = render(() => {
        ctrl = createQueueController({ appStore, sessionId });
        return null;
      });
      const lastSeen = new Map<string, string>([["a", "A0"], ["b", "B0"]]);
      let step = 0;

      for (let i = 0; i < 30; i++) {
        const items = host.snapshot().queue_items;
        if (items.length === 0) break;
        const target = at(items, nextRand() % items.length);
        const op = nextRand() % 7;
        step += 1;
        if (op === 0) {
          // Type new text without saving yet.
          const text = `${target.id}-v${step}`;
          lastSeen.set(target.id, text);
          ctrl.setDraftText(target.id, text, target.text);
        } else if (op === 1) {
          // Save current desired text.
          const text = ctrl.unsavedText(target.id) ?? target.text;
          lastSeen.set(target.id, text);
          await ctrl.update(target.id, text);
        } else if (op === 2 && items.length > 1) {
          // Remove item.
          lastSeen.delete(target.id);
          await ctrl.remove(target.id);
        } else if (op === 3) {
          // Send head.
          const headId = at(items, 0).id;
          const wantHead = lastSeen.get(headId);
          const beforeSent = host.sentTexts.length;
          await ctrl.send();
          if (host.sentTexts.length > beforeSent && wantHead !== undefined) {
            expect(host.sentTexts.at(-1)).toBe(wantHead);
            lastSeen.delete(headId);
          }
        } else if (op === 4) {
          // Toggle pause.
          await ctrl.setPaused(nextRand() % 2 === 0);
        } else if (op === 5) {
          // Cancel send.
          await ctrl.cancelSend();
        } else {
          // Host restart with same durable rows.
          const restarted = host.restartHost();
          flush(() => appStore.actions.setQueueDraft("chat-r", appStore.state.sessionViewEpoch, restarted));
        }
        await flushPromises();
        await flushPromises();

        // Check what the next turn would take right now: must NEVER be an older text than lastSeen.
        const taken = host.takeNextTurn();
        if (taken !== null) {
          const head = host.snapshot().queue_items[0];
          if (head && lastSeen.has(head.id)) {
            expect(taken).toBe(lastSeen.get(head.id));
          }
        }
      }
      view.unmount();
    }
  });

  it("keeps window A's hold when window B opens and escapes, even if a turn tries to start immediately", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;

    const storeA = createAppStore();
    storeA.actions.setSidecarStatus("connected");
    storeA.actions.setCurrentSession(makeSession("chat-two"));
    storeA.actions.setQueueDraft("chat-two", storeA.state.sessionViewEpoch, host.snapshot());

    const storeB = createAppStore();
    storeB.actions.setSidecarStatus("connected");
    storeB.actions.setCurrentSession(makeSession("chat-two"));
    storeB.actions.setQueueDraft("chat-two", storeB.state.sessionViewEpoch, host.snapshot());

    const [sidA] = createSignal("chat-two");
    const [sidB] = createSignal("chat-two");
    let ctrlA!: ReturnType<typeof createQueueController>;
    let ctrlB!: ReturnType<typeof createQueueController>;
    const viewA = render(() => {
      ctrlA = createQueueController({ appStore: storeA, sessionId: sidA, clientId: "window:a" });
      return null;
    });
    const viewB = render(() => {
      ctrlB = createQueueController({ appStore: storeB, sessionId: sidB, clientId: "window:b" });
      return null;
    });
    await flushPromises();

    // Window A edits a waiting message.
    flush(() => ctrlA.beginArrange());
    ctrlA.setDraftText("a", "A-editing", "A0");
    await flushPromises();
    expect(host.snapshot().arranging_clients).toEqual(["window:a"]);

    // Window B receives the draft showing window:a, opens an editor too, then closes with Escape.
    flush(() => storeB.actions.setQueueDraft("chat-two", storeB.state.sessionViewEpoch, host.snapshot()));
    await flushPromises();
    flush(() => ctrlB.beginArrange());
    await flushPromises();
    expect(host.snapshot().arranging_clients).toEqual(["window:a", "window:b"]);

    flush(() => ctrlB.endArrange());
    await flushPromises();

    // Directly after B's release — before A hears anything — the host checks whether a turn may start.
    expect(host.snapshot().arranging_clients).toEqual(["window:a"]);
    expect(host.isHeld()).toBe(true);
    expect(host.takeNextTurn()).toBeNull();

    viewB.unmount();
    viewA.unmount();
    await flushPromises();
  });

  it("releases its own hold on reconnect after Escape while disconnected", async () => {
    const host = makeStatefulHost(initialItems());
    activeClient = host.client;
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    appStore.actions.setCurrentSession(makeSession("chat-esc"));
    appStore.actions.setQueueDraft("chat-esc", appStore.state.sessionViewEpoch, host.snapshot());

    const [sid] = createSignal("chat-esc");
    let ctrl!: ReturnType<typeof createQueueController>;
    const view = render(() => {
      ctrl = createQueueController({ appStore, sessionId: sid, clientId: "window:esc" });
      return null;
    });
    await flushPromises();

    flush(() => ctrl.beginArrange());
    ctrl.setDraftText("a", "A-draft", "A0");
    await flushPromises();
    expect(host.snapshot().arranging_clients).toEqual(["window:esc"]);

    // Disconnect, then press Escape (discard + endArrange) while offline.
    activeClient = null;
    appStore.actions.setSidecarStatus("disconnected");
    ctrl.discardDraft("a");
    flush(() => ctrl.endArrange());
    await flushPromises();
    // Host still holds window:esc because the release could not be sent while offline.
    expect(host.snapshot().arranging_clients).toEqual(["window:esc"]);
    expect(host.isHeld()).toBe(true);

    // Reconnect and deliver the host's draft: window:esc sees itself in arranging_clients and releases.
    activeClient = host.client;
    appStore.actions.setSidecarStatus("connected");
    flush(() => appStore.actions.setQueueDraft("chat-esc", appStore.state.sessionViewEpoch, host.snapshot()));
    await flushPromises();
    await flushPromises();

    expect(host.snapshot().arranging_clients).toEqual([]);
    expect(host.isHeld()).toBe(false);
    expect(host.takeNextTurn()).toBe("A0");

    view.unmount();
    await flushPromises();
  });

  it("holds across two windows over random open/type/save/Escape/disconnect/restart/Resume sequences", async () => {
    for (const seed0 of [7, 23, 51]) {
      let seed = seed0;
      const nextRand = () => {
        seed = (seed * 1664525 + 1013904223) >>> 0;
        return seed;
      };
      const host = makeStatefulHost(initialItems());
      activeClient = host.client;

      const storeA = createAppStore();
      const storeB = createAppStore();
      for (const s of [storeA, storeB]) {
        s.actions.setSidecarStatus("connected");
        s.actions.setCurrentSession(makeSession("chat-2r"));
        s.actions.setQueueDraft("chat-2r", s.state.sessionViewEpoch, host.snapshot());
      }
      const [sidA] = createSignal("chat-2r");
      const [sidB] = createSignal("chat-2r");
      let ctrlA!: ReturnType<typeof createQueueController>;
      let ctrlB!: ReturnType<typeof createQueueController>;
      const viewA = render(() => {
        ctrlA = createQueueController({ appStore: storeA, sessionId: sidA, clientId: "window:a" });
        return null;
      });
      const viewB = render(() => {
        ctrlB = createQueueController({ appStore: storeB, sessionId: sidB, clientId: "window:b" });
        return null;
      });
      const open = [false, false];
      const stores = [storeA, storeB];
      const ctrls = [ctrlA, ctrlB];
      const syncDrafts = () => {
        const snap = host.snapshot();
        for (const s of stores) {
          flush(() => s.actions.setQueueDraft("chat-2r", s.state.sessionViewEpoch, snap));
        }
      };

      let step = 0;
      const views = [viewA, viewB];
      for (let i = 0; i < 40; i++) {
        step += 1;
        const w = nextRand() % 2;
        const op = nextRand() % 8;
        const ctrl = at(ctrls, w);
        const items = host.snapshot().queue_items;
        const target = at(items, 0);

        if (op === 0 && !open[w]) {
          // Open editor.
          open[w] = true;
          flush(() => ctrl.beginArrange());
        } else if (op === 1) {
          // Type unsaved text.
          ctrl.setDraftText(target.id, `w${w}-v${step}`, target.text);
        } else if (op === 2) {
          // Save current text.
          const text = ctrl.unsavedText(target.id) ?? target.text;
          await ctrl.update(target.id, text);
          syncDrafts();
        } else if (op === 3) {
          // Escape: discard and close editor.
          ctrl.discardDraft(target.id);
          if (open[w]) {
            open[w] = false;
            flush(() => ctrl.endArrange());
          }
        } else if (op === 4) {
          // Toggle disconnect/reconnect.
          if (activeClient) {
            activeClient = null;
            for (const s of stores) s.actions.setSidecarStatus("disconnected");
          } else {
            activeClient = host.client;
            for (const s of stores) s.actions.setSidecarStatus("connected");
            syncDrafts();
          }
        } else if (op === 5) {
          // Host restart keeping stored holds.
          const restarted = host.restartHost();
          for (const s of stores) {
            flush(() => s.actions.setQueueDraft("chat-2r", s.state.sessionViewEpoch, restarted));
          }
        } else if (op === 6) {
          // Leave and return to the chat in window w (unmount and remount controller on same store).
          at(views, w).unmount();
          open[w] = false;
          const sidSignal = w === 0 ? sidA : sidB;
          const cid = w === 0 ? "window:a" : "window:b";
          let remounted!: ReturnType<typeof createQueueController>;
          views[w] = render(() => {
            remounted = createQueueController({ appStore: at(stores, w), sessionId: sidSignal, clientId: cid });
            return null;
          });
          ctrls[w] = remounted;
        } else if (activeClient) {
          // Resume (clears all holds).
          await ctrl.setPaused(false);
          syncDrafts();
        }
        await flushPromises();
        await flushPromises();

        // Invariant: while any window's client_id is in arranging_clients, no turn starts.
        if (host.snapshot().arranging_clients && host.snapshot().arranging_clients!.length > 0) {
          expect(host.takeNextTurn()).toBeNull();
        }
      }

      // Reconnect, close both windows' editors & discard drafts -> queue must unblock and go on!
      activeClient = host.client;
      for (const s of stores) s.actions.setSidecarStatus("connected");
      for (let w = 0; w < 2; w++) {
        at(ctrls, w).discardDraft("a");
        at(ctrls, w).discardDraft("b");
        if (open[w]) {
          open[w] = false;
          flush(() => at(ctrls, w).endArrange());
        }
      }
      syncDrafts();
      await flushPromises();
      await flushPromises();
      expect(host.snapshot().arranging_clients).toEqual([]);
      expect(host.isHeld()).toBe(false);
      expect(host.takeNextTurn()).toBe(host.storedText("a"));

      at(views, 1).unmount();
      at(views, 0).unmount();
      await flushPromises();
    }
  });

  it("keeps hidden chat A's unsaved edit after a failed save when chat B's queue arrives in the same project", async () => {
    const hostA = makeStatefulHost([
      { id: "item-a", submitted_by: "u1", text: "A0", created_at: "2026-01-01T00:00:00Z" },
    ]);
    const hostB = makeStatefulHost([
      { id: "item-b", submitted_by: "u1", text: "B0", created_at: "2026-01-01T00:00:00Z" },
    ]);
    activeClient = stubClient({
      getSessionQueue: vi.fn(async (sid: string) => (sid === "chat-a" ? hostA.snapshot() : hostB.snapshot())),
      updateSessionQueue: vi.fn(async (sid: string, body: QueueMutateRequest) =>
        sid === "chat-a" ? hostA.client.updateSessionQueue(sid, body) : hostB.client.updateSessionQueue(sid, body),
      ),
    });

    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    appStore.actions.setCurrentSession(makeSession("chat-a"));
    appStore.actions.setQueueDraft("chat-a", appStore.state.sessionViewEpoch, hostA.snapshot());

    // Mount BOTH chat A and chat B controllers at once (as kept mounted for chats of one project).
    const [sidA] = createSignal("chat-a");
    const [sidB] = createSignal("chat-b");
    let ctrlA!: ReturnType<typeof createQueueController>;
    let ctrlB!: ReturnType<typeof createQueueController>;
    const viewA = render(() => {
      ctrlA = createQueueController({ appStore, sessionId: sidA, clientId: "window:proj" });
      return null;
    });
    const viewB = render(() => {
      ctrlB = createQueueController({ appStore, sessionId: sidB, clientId: "window:proj" });
      return null;
    });
    await flushPromises();

    // Edit item-a in chat A and fail the save with a revision conflict.
    hostA.deferNextUpdate();
    flush(() => ctrlA.beginArrange());
    ctrlA.setDraftText("item-a", "A-unsaved", "A0");
    const savePromise = ctrlA.update("item-a", "A-unsaved");
    await flushPromises();
    at(hostA.deferredUpdates, 0).failConflict();
    await savePromise;
    await flushPromises();
    expect(ctrlA.unsavedText("item-a")).toBe("A-unsaved");

    // Switch open chat to chat B while chat A stays mounted hidden; chat B's queue arrives.
    appStore.actions.setCurrentSession(makeSession("chat-b"));
    appStore.actions.setQueueDraft("chat-b", appStore.state.sessionViewEpoch, hostB.snapshot());
    await flushPromises();
    await flushPromises();

    // Chat A must still have its unsaved edit (not pruned by chat B's queue!).
    expect(ctrlA.unsavedText("item-a")).toBe("A-unsaved");
    expect(ctrlB.unsavedText("item-b")).toBeUndefined();
    expect(hostA.isHeld()).toBe(true);
    expect(hostA.takeNextTurn()).toBeNull();

    viewB.unmount();
    viewA.unmount();
    await flushPromises();
  });

  for (const action of ["send", "resume", "fireNow"] as const) {
    for (const outcome of ["succeeds", "fails"] as const) {
      it(`serializes ${action} behind an in-flight save across leave/reopen when the save ${outcome}`, async () => {
        const host = makeStatefulHost(initialItems());
        const seenOps: string[] = [];
        const baseUpdate = host.client.updateSessionQueue;
        activeClient = stubClient({
          getSessionQueue: host.client.getSessionQueue,
          updateSessionQueue: vi.fn(async (sid: string, body: QueueMutateRequest) => {
            if (!body.transient) seenOps.push(body.op);
            return await baseUpdate(sid, body);
          }),
        });

        const appStore = createAppStore();
        appStore.actions.setSidecarStatus("connected");
        appStore.actions.setCurrentSession(makeSession("chat-reopen"));
        appStore.actions.setQueueDraft("chat-reopen", appStore.state.sessionViewEpoch, host.snapshot());

        const [sid] = createSignal("chat-reopen");
        let ctrl1!: ReturnType<typeof createQueueController>;
        const view1 = render(() => {
          ctrl1 = createQueueController({ appStore, sessionId: sid, clientId: "window:reopen" });
          return null;
        });
        await flushPromises();

        // Start a save and hold it back on the host.
        host.deferNextUpdate();
        const saveP = ctrl1.update("a", "A-fresh");
        await flushPromises();
        expect(host.deferredUpdates.length).toBe(1);

        // Leave the project (unmount view1) and reopen it (mount view2 on the same store).
        view1.unmount();
        await flushPromises();
        let ctrl2!: ReturnType<typeof createQueueController>;
        const view2 = render(() => {
          ctrl2 = createQueueController({ appStore, sessionId: sid, clientId: "window:reopen" });
          return null;
        });
        await flushPromises();

        // Trigger Send / Resume / fireNow on the reopened view while the save is still in flight.
        const actionP =
          action === "send"
            ? ctrl2.send()
            : action === "resume"
              ? ctrl2.setPaused(false)
              : ctrl2.fireNow("a");
        await flushPromises();

        // Host must have received ONLY the save so far — action must wait behind it!
        expect(seenOps).toEqual(["update"]);

        if (outcome === "succeeds") {
          at(host.deferredUpdates, 0).resolve();
          await Promise.all([saveP, actionP]);
          await flushPromises();
          expect(seenOps[0]).toBe("update");
          expect(host.storedText("a") ?? host.sentTexts[0]).toBe("A-fresh");
          if (action === "send" || action === "fireNow") {
            expect(host.sentTexts).toEqual(["A-fresh"]);
          } else {
            expect(host.takeNextTurn()).toBe("A-fresh");
          }
        } else {
          at(host.deferredUpdates, 0).failConflict();
          await Promise.all([saveP, actionP]);
          await flushPromises();
          // Save failed -> action must NOT have run and nothing stale was sent!
          expect(seenOps).toEqual(["update"]);
          expect(host.sentTexts).toEqual([]);
          expect(host.isHeld()).toBe(true);
          expect(host.takeNextTurn()).toBeNull();
          expect(ctrl2.unsavedText("a")).toBe("A-fresh");
        }

        view2.unmount();
        await flushPromises();
      });
    }
  }
});
