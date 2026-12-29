import { createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import type { BriefingRequest, BriefingSnapshot } from "../api/types.ts";
import type { BriefingsClient } from "../api/http-capabilities/briefings.ts";
import {
  BRIEFING_DEBOUNCE_MS, BRIEFING_INACTIVE_LIMIT, applyBriefingEvent, briefingEntryCountForTests, requestBriefing, requestBriefingResync,
  resetBriefingLiveForTests, retryBriefing, setBriefingClient, setBriefingClockForTests, useBriefing, type BriefingTarget,
} from "./briefing-live.ts";
import { claimSummaryFade, clearSummaryFades, markSummaryShown } from "./summary-fade.ts";

class FakeClock {
  time = 0;
  private timers = new Map<number, { at: number; run: () => void }>();
  private next = 0;
  now = () => this.time;
  setTimeout = (run: () => void, ms: number) => {
    const id = ++this.next;
    this.timers.set(id, { at: this.time + ms, run });
    return id;
  };
  clearTimeout = (handle: unknown) => {
    this.timers.delete(handle as number);
  };
  advance(ms: number) {
    this.time += ms;
    for (const [id, timer] of [...this.timers]) {
      if (timer.at <= this.time) {
        this.timers.delete(id);
        timer.run();
      }
    }
  }
  pending() {
    return this.timers.size;
  }
}

function snapshot(over: Partial<BriefingSnapshot> = {}): BriefingSnapshot {
  return {
    profile_id: "tool_activity", profile_version: "1", target_key: "card", scope_fingerprint: "card", target: {},
    cache_epoch: "1", revision: "1", status: "idle", pending_sections: [], outcome: { state: "unknown" },
    section_failures: [], error_code: "", error_message: "", ...over,
  };
}

function stubClient(replies: BriefingSnapshot[]): BriefingsClient & { calls: BriefingRequest[] } {
  const calls: BriefingRequest[] = [];
  return {
    calls,
    requestBriefing: async (_project, req) => {
      calls.push(req);
      return replies.shift() ?? snapshot();
    },
    getBriefingRecord: async () => {
      throw new Error("unused");
    },
  };
}

const target: BriefingTarget = { profileId: "tool_activity", ref: { session_id: "s", tool_call_ids: ["t1"] } };
const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

function watch(projectId: string, wanted: BriefingTarget) {
  let dispose = () => {};
  const view = createRoot((done) => {
    dispose = done;
    return useBriefing(() => projectId, () => wanted);
  });
  flush();

  return { view, dispose };
}

afterEach(() => resetBriefingLiveForTests());

describe("briefing live store", () => {
  it("debounces automatic requests into one", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const client = stubClient([snapshot({ status: "idle", result: { summary: [], evidence_ref: { project_id: "p", record_id: "r" } } })]);
    setBriefingClient(() => client);
    for (let i = 0; i < 5; i++) requestBriefing("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS - 1);
    expect(client.calls).toHaveLength(0);
    clock.advance(1);
    await settle();
    expect(client.calls).toHaveLength(1);
    expect(client.calls[0]!.trigger).toBe("automatic");
  });

  it("keeps the newest epoch and revision whatever order they arrive in", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    setBriefingClient(() => stubClient([snapshot({ revision: "9" })]));
    const { view, dispose } = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    applyBriefingEvent("p", { kind: "snapshot", snapshot: snapshot({ revision: "10" }) });
    applyBriefingEvent("p", { kind: "snapshot", snapshot: snapshot({ revision: "2" }) });
    expect(view().snapshot?.revision).toBe("10");
    applyBriefingEvent("p", { kind: "snapshot", snapshot: snapshot({ cache_epoch: "2", revision: "1" }) });
    expect(view().snapshot?.cache_epoch).toBe("2");
    dispose();
  });

  it("reconciles once at the deadline and then stops waiting", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const pending = snapshot({ status: "pending", pending_sections: ["purpose"], reconcile_after_at: new Date(5000).toISOString() });
    const client = stubClient([pending, { ...pending, revision: "2" }]);
    setBriefingClient(() => client);
    const { view, dispose } = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(view().stalled).toBe(false);
    clock.advance(5000);
    await settle();
    expect(client.calls).toHaveLength(2);
    expect(view().stalled).toBe(true);
    expect(clock.pending()).toBe(0);
    dispose();
  });

  it("drops results from epochs a reset cleared", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    setBriefingClient(() => stubClient([snapshot()]));
    const { view, dispose } = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    applyBriefingEvent("p", { kind: "reset", profile_ids: ["tool_activity"], cache_epoch: "2" });
    expect(view().snapshot).toBeNull();
    applyBriefingEvent("p", { kind: "snapshot", snapshot: snapshot({ revision: "5" }) });
    expect(view().snapshot).toBeNull();
    dispose();
  });

  it("re-asks only watched targets after reconnect", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const client = stubClient([]);
    setBriefingClient(() => client);
    const watched = watch("p", target);
    requestBriefing("p", { profileId: "tool_activity", ref: { session_id: "s", tool_call_ids: ["other"] } });
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(client.calls).toHaveLength(2);
    requestBriefingResync();
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(client.calls).toHaveLength(3);
    watched.dispose();
  });

  it("bounds inactive targets", () => {
    setBriefingClockForTests(new FakeClock());
    setBriefingClient(() => null);
    for (let i = 0; i <= BRIEFING_INACTIVE_LIMIT + 10; i++) requestBriefing("p", { profileId: "tool_activity", ref: { n: i } });
    expect(briefingEntryCountForTests()).toBe(BRIEFING_INACTIVE_LIMIT);
    const watched = watch("p", { profileId: "tool_activity", ref: { n: "watched" } });
    for (let i = 0; i < 20; i++) requestBriefing("p", { profileId: "tool_activity", ref: { m: i } });
    expect(briefingEntryCountForTests()).toBe(BRIEFING_INACTIVE_LIMIT + 1);
    watched.dispose();
  });

  it("asks once for a target however many views watch it", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const client = stubClient([snapshot({ status: "idle" })]);
    setBriefingClient(() => client);
    for (let i = 0; i < 5; i++) {
      const view = watch("p", target);
      clock.advance(BRIEFING_DEBOUNCE_MS);
      await settle();
      view.dispose();
    }
    expect(client.calls).toHaveLength(1);
  });

  it("keeps a result that settles before the request's reply arrives", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const done = snapshot({ target_key: "quick", revision: "2", status: "complete" });
    setBriefingClient(() => ({
      ...stubClient([]),
      requestBriefing: async () => {
        applyBriefingEvent("p", { kind: "snapshot", snapshot: done });
        return snapshot({ target_key: "quick", revision: "1", status: "pending" });
      },
    }));
    const { view, dispose } = watch("p", { profileId: "tool_activity", ref: { session_id: "s", tool_call_ids: ["quick"] } });
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(view().snapshot?.status).toBe("complete");
    dispose();
  });

  it("delivers one host target's events to every request shape that names it", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const pending = snapshot({ profile_id: "source_step", target_key: "effect", status: "pending" });
    setBriefingClient(() => stubClient([pending, pending]));
    const step = watch("p", { profileId: "source_step", ref: { kind: "effect", target_key: "effect", scope: { kind: "file", file_id: "f" } } });
    const line = watch("p", { profileId: "source_step", ref: { kind: "effect", target_key: "effect" } });
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    applyBriefingEvent("p", { kind: "snapshot", snapshot: snapshot({ profile_id: "source_step", target_key: "effect", revision: "2", status: "complete" }) });
    expect(step.view().snapshot?.status).toBe("complete");
    expect(line.view().snapshot?.status).toBe("complete");
    step.dispose();
    line.dispose();
  });

  it("asks nothing for a view that closes before the debounce", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const client = stubClient([]);
    setBriefingClient(() => client);
    for (let i = 0; i < 5; i++) {
      const view = watch("p", { profileId: "source_step", ref: { target_key: `e${i}` } });
      clock.advance(BRIEFING_DEBOUNCE_MS - 1);
      view.dispose();
    }
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(client.calls).toHaveLength(0);
  });

  it("asks again on the next open when the last attempt ended without an answer", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const failed = snapshot({ status: "failed", error_code: "queue_expired" });
    const client = stubClient([failed, snapshot({ status: "pending", target_key: "card" }), snapshot({ status: "complete" })]);
    setBriefingClient(() => client);
    const first = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(first.view().snapshot?.status).toBe("failed");
    first.dispose();
    const reopened = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(client.calls).toHaveLength(2);
    reopened.dispose();
    const answered = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(client.calls).toHaveLength(2);
    answered.dispose();
  });

  it("asks again once, at once, when a person retries", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const client = stubClient([snapshot({ status: "failed", error_code: "queue_expired" }), snapshot({ status: "pending" })]);
    setBriefingClient(() => client);
    const view = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    retryBriefing("p", target);
    await settle();
    expect(client.calls.map((call) => call.trigger)).toEqual(["automatic", "manual"]);
    view.dispose();
  });

  it("marks a failed first request as missing, allows manual retry, and ignores a late failure after a good answer", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const pendingRejects: Array<(err: Error) => void> = [];
    const calls: BriefingRequest[] = [];
    let mode: "fail" | "succeed" | "hang-then-fail" = "fail";
    setBriefingClient(() => ({
      requestBriefing: async (_project, req) => {
        calls.push(req);
        if (mode === "fail") throw new Error("network down");
        if (mode === "hang-then-fail") {
          return new Promise<BriefingSnapshot>((_resolve, reject) => {
            pendingRejects.push(reject);
          });
        }
        return snapshot({ status: "complete", revision: "2" });
      },
      getBriefingRecord: async () => {
        throw new Error("unused");
      },
    }));

    const view = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(view.view().snapshot).toBeNull();
    expect(view.view().stalled).toBe(true);

    // Manual retry succeeds and clears stalled.
    mode = "succeed";
    retryBriefing("p", target);
    await settle();
    expect(view.view().snapshot?.status).toBe("complete");
    expect(view.view().stalled).toBe(false);
    view.dispose();

    // Late failure after a newer answer arrived must not overwrite the good answer.
    const lateTarget: BriefingTarget = { profileId: "tool_activity", ref: { session_id: "s", tool_call_ids: ["t-late"] } };
    mode = "hang-then-fail";
    const lateView = watch("p", lateTarget);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(pendingRejects).toHaveLength(1);

    mode = "succeed";
    retryBriefing("p", lateTarget);
    await settle();
    expect(lateView.view().snapshot?.status).toBe("complete");
    expect(lateView.view().stalled).toBe(false);

    pendingRejects.shift()!(new Error("late failure"));
    await settle();
    expect(lateView.view().snapshot?.status).toBe("complete");
    expect(lateView.view().stalled).toBe(false);
    lateView.dispose();
  });

  it("shares the newest known snapshot across two views of the same target when a finished event arrives early", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const pending = snapshot({
      profile_id: "source_step",
      target_key: "shared-target",
      revision: "1",
      status: "pending",
      reconcile_after_at: new Date(5000).toISOString(),
    });
    const resolvers: Array<(snap: BriefingSnapshot) => void> = [];
    setBriefingClient(() => ({
      requestBriefing: () => new Promise<BriefingSnapshot>((resolve) => resolvers.push(resolve)),
      getBriefingRecord: async () => {
        throw new Error("unused");
      },
    }));

    const viewA = watch("p", { profileId: "source_step", ref: { kind: "effect", target_key: "shared-target", scope: { kind: "file", file_id: "f" } } });
    const viewB = watch("p", { profileId: "source_step", ref: { kind: "effect", target_key: "shared-target" } });
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(resolvers).toHaveLength(2);

    // Finished event arrives before either HTTP reply returns.
    applyBriefingEvent("p", {
      kind: "snapshot",
      snapshot: snapshot({ profile_id: "source_step", target_key: "shared-target", revision: "2", status: "complete" }),
    });

    // Both HTTP replies resolve with the older pending snapshot.
    resolvers[0]!(pending);
    resolvers[1]!(pending);
    await settle();

    expect(viewA.view().snapshot?.status).toBe("complete");
    expect(viewB.view().snapshot?.status).toBe("complete");
    expect(viewB.view().snapshot?.revision).toBe("2");
    expect(clock.pending()).toBe(0);
    viewA.dispose();
    viewB.dispose();
  });

  it("never lowers a reset epoch floor on an older reset and clears fades only for the reset project", async () => {
    clearSummaryFades();
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const snapA = snapshot({
      cache_epoch: "1",
      revision: "1",
      status: "complete",
      result: { summary: [], evidence_ref: { project_id: "proj-a", record_id: "rec-a" } },
    });
    const snapB = snapshot({
      cache_epoch: "1",
      revision: "1",
      status: "complete",
      result: { summary: [], evidence_ref: { project_id: "proj-b", record_id: "rec-b" } },
    });
    setBriefingClient(() => ({
      requestBriefing: async (project) => (project === "proj-a" ? snapA : snapB),
      getBriefingRecord: async () => {
        throw new Error("unused");
      },
    }));
    const viewA = watch("proj-a", target);
    const viewB = watch("proj-b", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();

    markSummaryShown("rec-a\0activity");
    markSummaryShown("rec-b\0activity");
    expect(claimSummaryFade("rec-a\0activity")).toBe(false);
    expect(claimSummaryFade("rec-b\0activity")).toBe(false);

    // Reset proj-a to epoch 5: clears proj-a fade, preserves proj-b fade.
    applyBriefingEvent("proj-a", { kind: "reset", profile_ids: ["tool_activity"], cache_epoch: "5" });
    expect(viewA.view().snapshot).toBeNull();
    expect(viewB.view().snapshot?.result?.evidence_ref?.record_id).toBe("rec-b");
    expect(claimSummaryFade("rec-a\0activity")).toBe(true);
    expect(claimSummaryFade("rec-b\0activity")).toBe(false);

    // An older reset for proj-a (epoch 2) must not lower the floor from 5.
    applyBriefingEvent("proj-a", { kind: "reset", profile_ids: ["tool_activity"], cache_epoch: "2" });
    applyBriefingEvent("proj-a", { kind: "snapshot", snapshot: snapshot({ cache_epoch: "3", revision: "1", status: "complete" }) });
    expect(viewA.view().snapshot).toBeNull();

    viewA.dispose();
    viewB.dispose();
    clearSummaryFades();
  });

  it("keeps a pending summary stalled when manual retry fails and recovers on a second retry", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const pending = snapshot({
      status: "pending",
      revision: "1",
      pending_sections: ["purpose"],
      reconcile_after_at: new Date(5000).toISOString(),
    });
    const outcomes: Array<BriefingSnapshot | Error> = [
      pending,
      new Error("reconcile failed"),
      new Error("first manual retry failed"),
      snapshot({ status: "complete", revision: "2" }),
    ];
    const calls: BriefingRequest[] = [];
    setBriefingClient(() => ({
      requestBriefing: async (_project, req) => {
        calls.push(req);
        const next = outcomes.shift();
        if (next instanceof Error) throw next;
        return next ?? snapshot();
      },
      getBriefingRecord: async () => {
        throw new Error("unused");
      },
    }));

    const { view, dispose } = watch("p", target);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(view().snapshot?.status).toBe("pending");
    expect(view().stalled).toBe(false);

    // Reconciliation check fails -> stalled, no running timer.
    clock.advance(5000);
    await settle();
    expect(view().snapshot?.status).toBe("pending");
    expect(view().stalled).toBe(true);
    expect(clock.pending()).toBe(0);

    // First manual retry fails -> must be stalled again rather than waiting forever.
    retryBriefing("p", target);
    await settle();
    expect(view().snapshot?.status).toBe("pending");
    expect(view().stalled).toBe(true);
    expect(clock.pending()).toBe(0);

    // Second manual retry succeeds.
    retryBriefing("p", target);
    await settle();
    expect(view().snapshot?.status).toBe("complete");
    expect(view().stalled).toBe(false);
    expect(calls.map((c) => c.trigger)).toEqual(["automatic", "automatic", "manual", "manual"]);
    dispose();
  });

  it("stops waiting on both views of one target when both reconcile timers expire still pending, and delivers a later complete answer to both", async () => {
    const clock = new FakeClock();
    setBriefingClockForTests(clock);
    const targetA: BriefingTarget = { profileId: "source_step", ref: { kind: "effect", effect_id: "e1", alias: "a" } };
    const targetB: BriefingTarget = { profileId: "source_step", ref: { kind: "effect", effect_id: "e1", alias: "b" } };
    const pending = snapshot({
      profile_id: "source_step",
      target_key: "shared-target",
      status: "pending",
      revision: "1",
      pending_sections: ["purpose"],
      reconcile_after_at: new Date(5000).toISOString(),
    });
    const complete = snapshot({
      profile_id: "source_step",
      target_key: "shared-target",
      status: "complete",
      revision: "2",
    });
    const resolvers: Array<(snap: BriefingSnapshot) => void> = [];
    setBriefingClient(() => ({
      requestBriefing: () => new Promise<BriefingSnapshot>((resolve) => {
        resolvers.push(resolve);
      }),
      getBriefingRecord: async () => {
        throw new Error("unused");
      },
    }));

    const viewA = watch("p", targetA);
    const viewB = watch("p", targetB);
    clock.advance(BRIEFING_DEBOUNCE_MS);
    await settle();
    expect(resolvers).toHaveLength(2);
    resolvers.shift()!(pending);
    resolvers.shift()!(pending);
    await settle();
    expect(viewA.view().stalled).toBe(false);
    expect(viewB.view().stalled).toBe(false);

    // Both reconcile timers expire while still pending.
    clock.advance(5000);
    await settle();
    while (resolvers.length > 0) {
      resolvers.shift()!(pending);
      await settle();
    }
    expect(viewA.view().snapshot?.status).toBe("pending");
    expect(viewB.view().snapshot?.status).toBe("pending");
    expect(viewA.view().stalled).toBe(true);
    expect(viewB.view().stalled).toBe(true);
    expect(clock.pending()).toBe(0);

    // A later complete answer reaches both views.
    retryBriefing("p", targetA);
    await settle();
    resolvers.shift()!(complete);
    await settle();
    expect(viewA.view().snapshot?.status).toBe("complete");
    expect(viewB.view().snapshot?.status).toBe("complete");
    expect(viewA.view().stalled).toBe(false);
    expect(viewB.view().stalled).toBe(false);

    viewA.dispose();
    viewB.dispose();
  });
});
