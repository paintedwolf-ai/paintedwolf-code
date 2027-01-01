import { describe, expect, it } from "vitest";
import type { BoardWorker, WorkerTask } from "../../api/types.ts";
import {
  workerDispositionPresentation,
  workerFactActivityLine,
  workerMissingFactsLine,
  workerStateBadgeLabel,
  workerUnreadPresentation,
} from "./worker-state-presentation.ts";

function worker(overrides: Partial<WorkerTask> = {}): WorkerTask {
  return {
    id: "job-1",
    label: "implementer",
    agent_type: "implementer",
    status: "complete",
    created_at: "2026-11-15T01:00:00Z",
    ...overrides,
  };
}

function boardWorker(overrides: Partial<BoardWorker> = {}): BoardWorker {
  return {
    worker_id: "rec-1",
    name: "auth-impl",
    agent_type: "implementer",
    state: "idle",
    round: 1,
    unread_message_count: 0,
    ...overrides,
  };
}

describe("worker-state-presentation", () => {
  it("keeps unreadable instructions distinct from parked work and workspace recovery", () => {
    const current = worker({ status: "waiting", parked_reason: "old wait" });
    const damaged = boardWorker({ state: "recovering", reason: "instructions_unreadable" });
    const first = workerFactActivityLine(current, { ...damaged, round: 1 });
    expect(first).toBeTruthy();
    expect(first).not.toBe(workerFactActivityLine(current));
    for (const state of ["recovering", "working", "asking"] as const) {
      expect(workerFactActivityLine(current, { ...damaged, state, round: 1 })).toBe(first);
      expect(workerFactActivityLine(current, { ...damaged, state, round: 2 })).toMatch(/history/i);
    }
    const result = workerFactActivityLine(current, boardWorker({ state: "recovering", reason: "result_unreadable" }));
    expect(result).toBeTruthy();
    expect(result).not.toBe(first);
    for (const state of ["recovering", "working", "asking"] as const) {
      const round = workerFactActivityLine(current, boardWorker({ state, reason: "round_unreadable" }));
      expect(round).toBeTruthy();
      expect([first, result]).not.toContain(round);
    }
    const unknown = boardWorker({ state: "recovering", reason: "future_reason" as BoardWorker["reason"] });
    expect(workerFactActivityLine(current, unknown)).toBeNull();
    expect(workerStateBadgeLabel(current, unknown)).toBeUndefined();
  });

  it("names what an interruption left unsure only on the round it cut into", () => {
    const missing_work = { paths: ["app.txt"], paths_omitted: 2, folders: ["/kept/one"] };
    const board = boardWorker({ latest_job_id: "job-1", missing_work });
    const line = workerMissingFactsLine(worker({ status: "running" }), board);
    for (const fact of ["app.txt", "2", "/kept/one"]) expect(line).toContain(fact);
    expect(workerMissingFactsLine(worker({ id: "job-0" }), board)).toBeUndefined();
    expect(workerMissingFactsLine(worker(), boardWorker({ latest_job_id: "job-1" }))).toBeUndefined();
    const answers = [
      missing_work,
      { paths_unknown: true },
      { unread: true },
      { unread: true, paths: ["app.txt"], folders: ["/kept/one"] },
    ].map((answer) =>
      workerMissingFactsLine(worker(), boardWorker({ latest_job_id: "job-1", missing_work: answer })),
    );
    expect(new Set(answers).size).toBe(answers.length);
    for (const fact of ["app.txt", "/kept/one", "could not be read"]) expect(answers[3]).toContain(fact);
  });

  it("names every part of a stopped worker's record that could not be read", () => {
    const one = workerMissingFactsLine(worker({ status: "canceled", result: { unread_facts: ["scope"] } }));
    const two = workerMissingFactsLine(worker({ status: "canceled", result: { unread_facts: ["scope", "times"] } }));
    expect(one).toBeDefined();
    expect(two?.startsWith(one ?? "")).toBe(true);
    expect(two).not.toBe(one);
  });

  it("uses typed wait facts for badges and only then displays the parked reason", () => {
    const running = worker({ status: "running" });
    const stale = worker({ ...running, parked_reason: "old wait" });
    const active = boardWorker({ state: "working" });
    const withText = { ...active, parked_reason: "older wait" };
    expect(workerStateBadgeLabel(stale, withText)).toBe(workerStateBadgeLabel(running, active));
    expect(workerFactActivityLine(stale, withText)).toBe(workerFactActivityLine(running, active));
    const parked = boardWorker({ ...withText, reason: "parked" });
    expect(workerStateBadgeLabel(running, parked)).toBe(workerStateBadgeLabel(worker({ status: "waiting" })));
    expect(workerFactActivityLine(running, parked)).toContain(withText.parked_reason);
  });

  it("projects all worker states and badge labels without treating change ops as execution", () => {
    expect(workerStateBadgeLabel(undefined, undefined)).toBeUndefined();
    expect(workerStateBadgeLabel(worker({ status: "failed" }))).toBe("Failed");
    expect(workerStateBadgeLabel(worker({ status: "canceled" }))).toBeUndefined();
    expect(workerStateBadgeLabel(worker({ status: "running" }))).toBe("Working");
    expect(workerStateBadgeLabel(worker({ status: "waiting" }))).toBe("Parked");
    expect(
      workerStateBadgeLabel(
        worker({
          status: "pending",
          dependencies: [{ worker_id: "w0", state: "waiting" }],
        }),
      ),
    ).toBe("Waiting");
    expect(workerStateBadgeLabel(worker({ status: "pending" }))).toBe("Queued");
    expect(
      workerStateBadgeLabel(worker({ result: { status: "needs_decision", summary: "Pick one" } })),
    ).toBe("Asking");
    expect(workerStateBadgeLabel(worker({ result_disposition: "unaccounted" }))).toBe("Delivered");
    expect(workerStateBadgeLabel(worker({ result_disposition: "landed" }))).toBe("Idle");
    expect(workerStateBadgeLabel(worker({ result_disposition: "rejected" }))).toBe("Idle");
    expect(workerStateBadgeLabel(worker({ result_disposition: "shelved" }))).toBe("Idle");

    expect(
      workerStateBadgeLabel(worker({ status: "running" }), undefined, {
        jobId: "job-1",
        childSessionId: "child-1",
        checkpointId: "cp-1",
        kind: "tool_approval",
        commandSummary: "cargo test",
      }),
    ).toBe("Waiting for approval");
    expect(workerStateBadgeLabel(worker({ status: "waiting", parked_reason: "dev server" }))).toBe(
      "Parked",
    );
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "planned" }))).toBe("Planned");
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "waiting" }))).toBe("Waiting");
    expect(
      workerStateBadgeLabel(undefined, boardWorker({ state: "working", reason: "queued" })),
    ).toBe("Queued");
    expect(workerStateBadgeLabel(worker({ status: "running" }))).toBe("Working");
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "asking" }))).toBe("Asking");
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "delivered" }))).toBe("Delivered");
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "idle" }))).toBe("Idle");
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "failed" }))).toBe("Failed");
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "recovering" }))).toBe(
      "Recovering",
    );
    expect(workerStateBadgeLabel(undefined, boardWorker({ state: "closed" }))).toBe("Closed");
    expect(workerStateBadgeLabel(worker({ status: "canceled" }))).toBeUndefined();
  });

  it("separates result disposition badges from unread worker message counts", () => {
    expect(workerDispositionPresentation(worker())).toBeUndefined();
    expect(workerDispositionPresentation(worker({ result_disposition: "unaccounted" }))).toEqual({
      disposition: "unaccounted",
      label: "Not accounted for",
    });
    expect(workerDispositionPresentation(worker({ result_disposition: "accounted" }))).toEqual({
      disposition: "accounted",
      label: "Accounted for",
    });
    expect(workerDispositionPresentation(worker({ result_disposition: "open" }))).toEqual({
      disposition: "open",
      label: "Open changes",
    });
    expect(workerDispositionPresentation(worker({ result_disposition: "landed" }))).toEqual({
      disposition: "landed",
      label: "Landed",
    });
    expect(workerDispositionPresentation(worker({ result_disposition: "rejected" }))).toEqual({
      disposition: "rejected",
      label: "Rejected",
    });
    expect(
      workerDispositionPresentation(
        worker({ result_disposition: "shelved", shelve_reason: "after auth migration" }),
      ),
    ).toEqual({
      disposition: "shelved",
      label: "Shelved · after auth migration",
      shelveReason: "after auth migration",
    });

    expect(workerUnreadPresentation(boardWorker({ unread_message_count: 0 }))).toBeUndefined();
    expect(workerUnreadPresentation(boardWorker({ unread_message_count: 1 }))).toEqual({
      count: 1,
      label: "1 unread message",
    });
    expect(workerUnreadPresentation(boardWorker({ unread_message_count: 3 }))).toEqual({
      count: 3,
      label: "3 unread messages",
    });
  });

  it("renders activity lines for approval, recovery, asking, parked, failure, round, shelve, and workspace reset", () => {
    expect(
      workerFactActivityLine(worker(), undefined, {
        jobId: "job-1",
        childSessionId: "child-1",
        checkpointId: "cp-1",
        kind: "tool_approval",
        commandSummary: "rm -rf build",
      }),
    ).toBe("Waiting for approval · rm -rf build");
    expect(workerFactActivityLine(undefined, boardWorker({ state: "recovering" }))).toBeNull();
    expect(workerFactActivityLine(undefined, boardWorker({ state: "recovering", reason: "recovery_required" }))).toBe(
      "Recovering interrupted workspace settlement",
    );
    expect(
      workerFactActivityLine(
        undefined,
        boardWorker({ state: "asking", question: "Should refresh rotate keys?" }),
      ),
    ).toBe("Asking: Should refresh rotate keys?");
    expect(
      workerFactActivityLine(worker({ status: "waiting", parked_reason: "waiting on port 5432" })),
    ).toBe("Parked · waiting on port 5432");
    expect(
      workerFactActivityLine(
        worker({
          status: "failed",
          failure: {
            code: "WORKSPACE_DISK_FULL",
            title: "Workspace disk full",
            message: "Workspace disk is full",
          },
        }),
      ),
    ).toBe("Workspace disk is full");
    expect(workerFactActivityLine(undefined, boardWorker({ state: "waiting" }))).toBe(
      "Waiting on prerequisites",
    );
    expect(
      workerFactActivityLine(undefined, boardWorker({ state: "waiting", reason: "run_paused", state_label: "waiting (run paused)" })),
    ).toBe("Held while the workflow is paused");
    expect(
      workerFactActivityLine(
        worker({ status: "running", round: 2 }),
        boardWorker({ state: "working", round: 2, about: "Tightening token validation" }),
      ),
    ).toBe("Round 2 · Tightening token validation");
    expect(
      workerFactActivityLine(
        worker({
          result_disposition: "shelved",
          shelve_reason: "defer until schema lands",
          result: { summary: "Prepared migration" },
        }),
      ),
    ).toBe("Prepared migration · Shelved — defer until schema lands");
    expect(
      workerFactActivityLine(undefined, boardWorker({ state: "idle", workspace_state: "refreshed" })),
    ).toBe("Workspace refreshed");
    expect(
      workerFactActivityLine(undefined, boardWorker({ state: "idle", workspace_state: "reset" })),
    ).toBe("Workspace reset");
    expect(
      workerFactActivityLine(
        worker({ status: "complete", result: { summary: "Done" } }),
        boardWorker({ state: "idle", result_disposition: "open", workspace_state: "unreadable" }),
      ),
    ).toBe("Saved changes are missing or damaged");
  });
});
