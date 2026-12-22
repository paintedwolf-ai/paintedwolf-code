import { describe, expect, it } from "vitest";
import {
  mergeWorkerHistoryMessages,
  mergeWorkerHistoryRounds,
  workerHistorySectionId,
  workerHistorySenderLabel,
  workerInstructionStatusLabel,
  workerRoundAdmitsOperation,
  workerRoundDisposition,
  workerRoundNextLabel,
  workerRoundNextRefusedLabel,
  workerRoundStartedByLabel,
} from "./worker-history-model.ts";

describe("worker-history-model", () => {
  it("formats sender roles, instruction statuses, section ids, and round dispositions", () => {
    expect(workerHistorySectionId("job-1")).toBe("worker-history-job-1");
    expect(workerHistorySenderLabel("coordinator")).toBe("Coordinator");
    expect(workerHistorySenderLabel("worker")).toBe("Worker");
    expect(workerHistorySenderLabel("person")).toBe("You");
    expect(workerHistorySenderLabel("host")).toBe("Host");
    expect(workerInstructionStatusLabel("applied")).toBe("Applied");
    expect(workerInstructionStatusLabel("queued")).toBe("Queued");
    expect(workerInstructionStatusLabel("not_applied")).toBeUndefined();

    expect(workerRoundStartedByLabel("continuation")).toBe("Continuation");
    expect(workerRoundStartedByLabel("dispatch")).toBeUndefined();
    expect(workerRoundStartedByLabel("instruction")).toBeUndefined();
    expect(workerRoundStartedByLabel(undefined)).toBeUndefined();

    expect(workerRoundNextLabel({ next_round: 2 })).toBe("Continued in round 2");
    expect(workerRoundNextLabel({ next_refused: "results_waiting" })).toBe("Stopped: results waiting");
    expect(workerRoundNextLabel({})).toBeUndefined();
    expect(workerRoundNextRefusedLabel("spend_limit")).toBe("Stopped: spend limit reached");
    expect(workerRoundNextRefusedLabel("workflow_stopped")).toBe("Stopped: workflow stopped");
    expect(workerRoundNextRefusedLabel("approval_withdrawn")).toBe("Stopped: approval withdrawn");
    expect(workerRoundNextRefusedLabel("result_unsealed")).toBe("Stopped: result unsealed");
    expect(workerRoundNextRefusedLabel("write_overlap")).toBe("Stopped: write overlap");
    expect(workerRoundNextRefusedLabel("coordination_denied")).toBe("Stopped: coordination denied");

    expect(workerRoundAdmitsOperation({ operations: ["preview", "promote", "review"] }, "preview")).toBe(true);
    expect(workerRoundAdmitsOperation({ operations: ["preview", "promote", "review"] }, "reject")).toBe(false);
    expect(workerRoundAdmitsOperation({ operations: [] }, "account")).toBe(false);
    expect(workerRoundAdmitsOperation({}, "promote")).toBe(false);

    expect(
      workerRoundDisposition(
        {
          ordinal: 1,
          worker_id: "job-1",
          result_disposition: "shelved",
          shelve_reason: "hold for release",
          created_at: "2026-11-15T01:00:00Z",
        },
      ),
    ).toEqual({
      disposition: "shelved",
      label: "Shelved · hold for release",
      shelveReason: "hold for release",
    });
  });

  it("merges paged messages and rounds in ascending order without duplicates", () => {
    const mergedMessages = mergeWorkerHistoryMessages(
      [
        {
          seq: 3,
          sender_role: "coordinator",
          body: "updated",
          delivered: true,
          instruction_status: "queued",
          created_at: "2026-11-15T01:03:00Z",
        },
      ],
      [
        {
          seq: 1,
          sender_role: "worker",
          body: "question",
          delivered: true,
          needs_reply: true,
          created_at: "2026-11-15T01:01:00Z",
        },
        {
          seq: 3,
          sender_role: "coordinator",
          body: "updated",
          delivered: true,
          instruction_status: "applied",
          created_at: "2026-11-15T01:03:00Z",
        },
      ],
    );
    expect(mergedMessages.map((m) => [m.seq, m.instruction_status])).toEqual([
      [1, undefined],
      [3, "applied"],
    ]);

    const mergedRounds = mergeWorkerHistoryRounds(
      [{ ordinal: 2, worker_id: "job-2", created_at: "2026-11-15T01:05:00Z" }],
      [
        { ordinal: 1, worker_id: "job-1", created_at: "2026-11-15T01:00:00Z" },
        {
          ordinal: 2,
          worker_id: "job-2",
          result_disposition: "landed",
          created_at: "2026-11-15T01:05:00Z",
        },
      ],
    );
    expect(mergedRounds.map((r) => [r.ordinal, r.result_disposition])).toEqual([
      [1, undefined],
      [2, "landed"],
    ]);
  });
});
