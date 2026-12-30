import { describe, expect, it, vi } from "vitest";
import { subscribeEvents } from "./events.ts";
import { createAppStore } from "../store/app-state.ts";

describe("subscribeEvents integration", () => {
  it("worker topic updates store and sets reconnecting on drop", async () => {
    const appStore = createAppStore();
    let emit: ((chunk: { data?: string; comment?: string }) => void) | undefined;

    async function* mockConnect() {
      yield { comment: "connected" };
      while (true) {
        const chunk = await new Promise<{ data?: string; comment?: string }>(
          (resolve) => {
            emit = resolve;
          },
        );
        yield chunk;
        if (chunk.data === "END") return;
      }
    }

    const reconnectAttempts: { attempt: number; delay: number }[] = [];
    const sub = subscribeEvents(
      { baseUrl: "http://127.0.0.1:8787", apiToken: "tok" },
      "proj-1",
      {},
      {
        appStore,
        storeActions: appStore.actions,
        connect: () => mockConnect(),
        onReconnectAttempt: (attempt, delay) => {
          reconnectAttempts.push({ attempt, delay });
        },
      },
    );

    await vi.waitFor(() => {
      expect(emit).toBeDefined();
      expect(appStore.state.sidecarStatus).toBe("connected");
    });

    appStore.actions.setWorkers([
      {
        label: "implementer",
        id: "task-1",
        agent_type: "implementer",
        status: "running",
        created_at: "t",
      },
    ]);

    const delivered = emit;
    emit!({
      data: JSON.stringify({
        v: 1,
        event_id: "11111111-1111-4111-8111-111111111111",
        cursor: "cursor-1",
        topic: "worker",
        published_at: "2026-01-01T00:00:00Z",
        scope: { kind: "project", project_id: "proj-1" },
        data: { worker_id: "task-1", label: "implementer", parent_session_id: "parent", status: "complete" },
      }),
    });

    await vi.waitFor(() => {
      expect(appStore.state.workers[0]).toMatchObject({ project_id: "proj-1", parent_session_id: "parent", status: "complete" });
    });

    // The stream ends: the subscription updates sidecarStatus and reports a reconnect attempt.
    await vi.waitFor(() => expect(emit).not.toBe(delivered));
    emit!({ data: "END" });
    await vi.waitFor(() => expect(appStore.state.sidecarStatus).toBe("reconnecting"));
    expect(reconnectAttempts).toEqual([{ attempt: 1, delay: 2000 }]);

    void sub.close();
  });
});
