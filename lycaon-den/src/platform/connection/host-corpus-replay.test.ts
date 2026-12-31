import {
  bindFixtureServices,
  createFixtureApp,
  createLycaonClient,
  installConnectionFixtureCleanup,
  lastSubscribeHandlers,
  lastSubscribeOptions,
  loadModule,
} from "./app-connection-test-fixture.ts";

import { describe, expect, it, vi } from "vitest";

import type { EventSubscriptionOptions } from "../../api/events.ts";
import type { EventEnvelope, EventScope, ProjectEvent } from "../../api/types.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { readHostCorpus } from "../../test/host-corpus.ts";

installConnectionFixtureCleanup();

/** What the host's conformance sweep published, in delivery order. */
const hostEvents = readHostCorpus().events;

describe("host corpus replay", () => {
  it("parses every envelope the host published", async () => {
    const { parseEventEnvelope } = await vi.importActual<typeof import("../../api/events-sse.ts")>("../../api/events-sse.ts");
    const refused = hostEvents.filter(envelope => parseEventEnvelope(JSON.stringify(envelope)) === null);
    expect(refused.map(envelope => `${envelope.topic} ${envelope.event_id}`)).toEqual([]);
  });

  it("applies every envelope the host published through the app's handlers", async () => {
    const queuedPromotionEvent = hostEvents.find(
      (envelope): envelope is Extract<EventEnvelope, { topic: "project" }> =>
        envelope.topic === "project" &&
        envelope.data.project?.is_draft === true &&
        envelope.data.project.promotion?.phase === "queued",
    );
    expect(
      queuedPromotionEvent,
      "host corpus must include a queued draft promotion project event",
    ).toBeDefined();
    const recordedProject = queuedPromotionEvent!.data.project!;

    const mod = await loadModule();
    const appStore = createFixtureApp();
    let unsubscribeProjectEvents: (() => void) | undefined;
    const projectsStore = createProjectsStore(mod.getLycaonClient, {
      onProjectEvent: (cb) => {
        unsubscribeProjectEvents = mod.onProjectEvent(cb);
        return unsubscribeProjectEvents;
      },
    });
    bindFixtureServices(mod, { projects: projectsStore });
    createLycaonClient.mockReturnValue({ listProjects: vi.fn(async () => []) });

    try {
      await mod.connectAppBackend(appStore);
      const handlers = lastSubscribeHandlers!;
      const options = lastSubscribeOptions!;
      expect(handlers).toBeDefined();

      const { subscribeEvents } = await vi.importActual<typeof import("../../api/events.ts")>("../../api/events.ts");
      const errors: unknown[] = [];
      const resumedAfter: (string | undefined)[] = [];
      // The stream ends after the last envelope. The client reopens from the
      // cursor of the last envelope it applied, so a failed apply resumes earlier.
      async function* replay(_c: unknown, _p: string, signal: AbortSignal, after?: string) {
        yield { comment: "connected" };
        if (resumedAfter.push(after) > 1) {
          await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
          return;
        }
        for (const envelope of hostEvents) {
          yield { data: JSON.stringify(envelope) };
        }
      }
      // The fixture records the app's options with a narrower type than the real subscription takes.
      const appOptions = options as EventSubscriptionOptions;
      const subscription = subscribeEvents({ baseUrl: "http://127.0.0.1:8787", apiToken: "tok" }, "", handlers as never, {
        ...appOptions,
        appStore,
        storeActions: appStore.actions,
        onReconcile: async () => {},
        onError: err => { errors.push(err); },
        connect: replay,
      });
      await subscription.ready;
      await vi.waitFor(() => {
        const stored = projectsStore.byId(recordedProject.id);
        expect(stored?.is_draft).toBe(true);
        expect(stored?.promotion).toEqual(recordedProject.promotion);
      });
      expect(resumedAfter).toHaveLength(1);

      await vi.waitFor(() => {
        subscription.wakeReconnect();
        expect(resumedAfter).toHaveLength(2);
      });
      await subscription.close();

      expect(resumedAfter[1]).toBe(hostEvents.at(-1)?.cursor);
      expect(errors, "only the stream's end, never a failed apply").toHaveLength(1);

      // Clearing control: a follow-up project update without promotion clears the stored queued state.
      expect(handlers.project).toBeDefined();
      const deliverProject = handlers.project as unknown as (
        ev: ProjectEvent,
        scope: EventScope,
      ) => void;
      deliverProject(
        {
          ...queuedPromotionEvent!.data,
          project: { ...recordedProject, promotion: null },
        },
        queuedPromotionEvent!.scope,
      );
      expect(projectsStore.byId(recordedProject.id)?.promotion).toBeNull();
    } finally {
      unsubscribeProjectEvents?.();
    }
  });
});
