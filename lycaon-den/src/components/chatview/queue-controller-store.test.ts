import { createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { QueueDraft, QueueMutateRequest } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { createAppStore } from "../../store/app-state.ts";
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
        return { queue_items: [], hold: entry.hold || entry.arranging, sending: false, revision: entry.revision };
      }),
      updateSessionQueue: vi.fn(async (sessionId: string, body: QueueMutateRequest): Promise<QueueDraft> => {
        calls.push({ sessionId, body });
        const entry = hostState.get(sessionId) ?? { revision: 0, hold: false, arranging: false };
        if (body.op === "hold" && body.transient) {
          // Transient arrange hold does not check expected_revision.
          entry.arranging = Boolean(body.hold);
          entry.revision += 1;
          hostState.set(sessionId, entry);
          return { queue_items: [], hold: entry.hold || entry.arranging, sending: false, revision: entry.revision };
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
        return { queue_items: [], hold: entry.hold || entry.arranging, sending: false, revision: entry.revision };
      }),
    };
    activeClient = client as unknown as LycaonClient;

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
      body: { op: "hold", hold: true, transient: true, expected_revision: 5 },
    });
    expect(calls[1]).toEqual({
      sessionId: "chat-a",
      body: { op: "hold", hold: false, transient: true, expected_revision: 99 },
    });
    expect(hostState.get("chat-a")?.arranging).toBe(false);
    expect(hostState.get("chat-b")?.arranging).toBe(false);
  });
});
