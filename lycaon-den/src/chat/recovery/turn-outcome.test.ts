import { flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { refreshSessionSnapshot } from "../../api/session-snapshot-refresh.ts";
import type { Session, SessionBootstrap, SessionIdleDisposition } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { turnOutcome } from "./turn-outcome.ts";

const session = (id: string, over: Partial<Session> = {}): Session => ({
  id, root_session_id: id, project_id: "p1", owner_person_id: "person", posture: "build",
  mode: "agent", started: true, status: "idle", created_at: "t", activity_at: "t", updated_at: "t", ...over,
});

function bootstrap(chat: Session): SessionBootstrap {
  return {
    event_cursor: "", session: chat,
    transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
    progress: { steps: [], revision: 0 },
    turn_clock: { session_id: chat.id, active_ms: 0, work_ms: 0, running: false },
    findings: { findings: [], revision: 0 },
    queue: { queue_items: [], hold: false, sending: false, revision: 0 },
    coordinator: {}, background_outputs: [], previews: [], workers: [], checkpoints: [],
  };
}

const shown = (store: AppStore) => {
  flush();
  return turnOutcome(store.state.currentSession);
};

type Tell = (store: AppStore, outcome: SessionIdleDisposition | undefined) => void | Promise<void>;

/** Every way the host tells a window how the last turn ended. */
const TELLINGS: Record<string, Tell> = {
  "the event that ends the turn": (store, idle_disposition) => {
    store.actions.mergeSession({ id: "s1", status: "busy" });
    store.actions.mergeSession({ id: "s1", status: "idle", ...(idle_disposition ? { idle_disposition } : {}) });
  },
  "opening the chat": (store, idle_disposition) =>
    store.actions.installSessionBootstrap(bootstrap(session("s1", { idle_disposition }))),
  "returning from another chat": (store, idle_disposition) => {
    store.actions.setCurrentSession(session("s2"));
    store.actions.installSessionBootstrap(bootstrap(session("s1", { idle_disposition })));
  },
  "reading the chat again": async (store, idle_disposition) => {
    flush();
    const answer = session("s1", idle_disposition ? { idle_disposition } : {});
    await refreshSessionSnapshot(store, stubClient({ getSession: async () => answer }), "s1");
  },
};

describe.each(Object.entries(TELLINGS))("a turn's outcome learned by %s", (_name, tell) => {
  it.each([
    ["turn_error", "turn_error"],
    ["interrupted", "interrupted"],
    ["user_stopped", "user_stopped"],
    ["completed", undefined],
    [undefined, undefined],
  ] as const)("replaces an earlier one with %s", async (ended, marker) => {
    const store = createAppStore();
    store.actions.setCurrentSession(session("s1", { idle_disposition: ended === "turn_error" ? "interrupted" : "turn_error" }));
    await tell(store, ended);
    expect(shown(store)).toBe(marker);
  });

  it("stays until the next turn begins", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(session("s1"));
    await tell(store, "turn_error");
    store.actions.mergeSession({ id: "s1", status: "idle", title: "Renamed" });
    store.actions.mergeSession({ id: "s2", status: "busy" });
    expect(shown(store)).toBe("turn_error");
    store.actions.mergeSession({ id: "s1", status: "busy" });
    expect(shown(store)).toBeUndefined();
  });
});
