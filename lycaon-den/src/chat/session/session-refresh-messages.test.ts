import { describe, expect, it, vi } from "vitest";
import type { Message, Session, SessionBootstrap } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { applyMessageEvent } from "../transcript/projection/message-events.ts";
import { reconcileActiveScope } from "./session-reconcile.ts";

const stream = vi.hoisted(() => ({ resumeAfter: (_cursor: string) => {} }));
vi.mock("../../platform/connection/app-connection.ts", async (original) => ({
  ...await original<typeof import("../../platform/connection/app-connection.ts")>(),
  resumeProjectEventsAfter: (cursor: string) => stream.resumeAfter(cursor),
}));

const session: Session = {
  id: "s1", root_session_id: "s1", project_id: "p1", owner_person_id: "person",
  posture: "build", mode: "agent", started: true, status: "idle",
  created_at: "t", activity_at: "t", updated_at: "t",
};

/** A host with one chat, whose events reach the app in order from its cursor. */
function chatHost(loaded: boolean) {
  const store = createAppStore();
  store.actions.setCurrentSession(session);
  if (loaded) store.actions.installTranscriptBaseline(session.id, [], 0);
  const messages: Message[] = [];
  let delivered = 0;
  stream.resumeAfter = (cursor) => { delivered = Number(cursor); };
  return {
    store,
    say: () => {
      const seq = messages.length + 1;
      messages.push({
        id: `m${seq}`, role: "assistant", origin: "model", authority: "none", trust_tier: "trusted",
        content: `Message ${seq}`, created_at: "t", seq,
      });
    },
    deliver: () => {
      for (const message of messages.slice(delivered)) {
        applyMessageEvent(store, { session_id: session.id, op: "append", message });
      }
      delivered = messages.length;
    },
    snapshot: (): SessionBootstrap => ({
      event_cursor: String(messages.length), session,
      transcript: { messages: [...messages], watermark: messages.length, turn_clocks: {}, turn_loads: {} },
      progress: { steps: [], revision: 0 },
      turn_clock: { session_id: session.id, active_ms: 0, work_ms: 0, running: false },
      findings: { findings: [], revision: 0 },
      queue: { queue_items: [], hold: false, sending: false, revision: 0 },
      coordinator: {}, background_outputs: [], previews: [], workers: [], checkpoints: [],
    }),
    shown: () => store.state.messages.map(({ id }) => id),
    said: () => messages.map(({ id }) => id),
  };
}

const OUTCOMES = ["answers", "bootstrap fails", "workflow fails"] as const;
type Outcome = (typeof OUTCOMES)[number];

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<T>((accept, refuse) => { resolve = accept; reject = refuse; });
  promise.catch(() => undefined);
  return { promise, resolve, reject };
}

/** One refresh in three steps: it starts, its bootstrap settles, its workflow read settles. */
function refresh(host: ReturnType<typeof chatHost>, outcome: Outcome): (() => Promise<void>)[] {
  const bootstrap = deferred<SessionBootstrap>();
  const workflow = deferred<undefined>();
  const client = stubClient({
    getSessionBootstrap: () => bootstrap.promise,
    getActiveWorkflowRun: () => workflow.promise,
    listSessionWorkflowRuns: async () => ({ runs: [] }),
    listWorkflows: async () => [],
    listBlueprints: async () => [],
  });
  let done = Promise.resolve<unknown>(undefined);
  return [
    async () => { done = reconcileActiveScope(host.store, client, []).catch(() => undefined); },
    async () => {
      if (outcome === "bootstrap fails") bootstrap.reject(new Error("offline"));
      else bootstrap.resolve(host.snapshot());
      await new Promise<void>((resolve) => { setTimeout(resolve, 0); });
    },
    async () => {
      if (outcome === "workflow fails") workflow.reject(new Error("workflow unavailable"));
      else workflow.resolve(undefined);
      await done;
    },
  ];
}

/** Every order of the steps of `counts.length` refreshes that keeps each refresh's own order. */
function interleavings(counts: readonly number[]): number[][] {
  if (counts.every((count) => count === 0)) return [[]];
  return counts.flatMap((count, index) => count === 0 ? [] :
    interleavings(counts.map((other, at) => at === index ? other - 1 : other)).map((rest) => [index, ...rest]));
}

describe("messages that arrive while an open chat refreshes", () => {
  const cases = [
    ...OUTCOMES.map((outcome) => [outcome]),
    ...OUTCOMES.flatMap((first) => OUTCOMES.map((second) => [first, second])),
  ];

  it.each(cases.flatMap((outcomes) => [true, false].map((loaded) => ({ outcomes, loaded }))))("shows them all, whatever the order: $outcomes, chat loaded before: $loaded", async ({ outcomes, loaded }) => {
    for (const order of interleavings(outcomes.map(() => 3))) {
      // The stream delivers nothing for a different number of steps in each run.
      for (let silent = 0; silent <= order.length; silent++) {
        const host = chatHost(loaded);
        host.say();
        host.deliver();
        const refreshes = outcomes.map((outcome) => refresh(host, outcome));
        for (const [position, index] of order.entries()) {
          host.say();
          if (position >= silent) host.deliver();
          await refreshes[index]!.shift()!();
        }
        host.deliver();
        const run = `order ${order.join("")}, silent for ${silent}`;
        expect(host.shown(), run).toEqual(host.said());
        expect(host.store.state.chatHydrationLock, run).toBeUndefined();
      }
    }
  });
});
