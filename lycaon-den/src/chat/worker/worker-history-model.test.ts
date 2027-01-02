import { describe, expect, it } from "vitest";
import {
  allWorkerMessageReadStates,
  allWorkerMessageSenderRoles,
  allWorkerReplyStates,
} from "../../api/enum-registries.ts";
import {
  COMPLETION_LEG_STATUS,
  WORKER_ROUND_STARTED_BY,
} from "../../api/vocab.generated.ts";
import {
  mergeWorkerHistoryMessages,
  mergeWorkerHistoryRounds,
  workerHistorySectionId,
  workerHistorySenderLabel,
  workerMessageReadStateLabel,
  workerReplyStateLabel,
  workerRoundChangedFiles,
  workerRoundDisposition,
  workerRoundNextRefusedLabel,
  workerRoundStartedByLabel,
  workerRoundStatusLabel,
} from "./worker-history-model.ts";

describe("worker-history-model", () => {
  it("maps every generated sender role, read state, and reply state to its label", () => {
    expect(workerHistorySectionId("job-1")).toBe("worker-history-job-1");

    const senderLabels: Record<string, string> = {
      coordinator: "Coordinator",
      worker: "Worker",
      person: "You",
      host: "Host",
    };
    for (const role of allWorkerMessageSenderRoles()) {
      expect(workerHistorySenderLabel(role)).toBe(senderLabels[role]);
    }

    const readStates: Record<string, string> = {
      read: "Read",
      unread: "Unread",
      blocked: "Could not be shown",
    };
    for (const state of allWorkerMessageReadStates()) {
      expect(workerMessageReadStateLabel(state)).toBe(readStates[state]);
    }

    const replyStates: Record<string, string> = {
      waiting: "Waiting for a reply",
      answered: "Answered",
      ended: "Closed without a reply",
    };
    for (const state of allWorkerReplyStates()) {
      expect(workerReplyStateLabel(state)).toBe(replyStates[state]);
    }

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
          read: false,
          read_state: "unread",
          created_at: "2026-11-15T01:03:00Z",
        },
      ],
      [
        {
          seq: 1,
          sender_role: "worker",
          body: "question",
          read: true,
          read_state: "read",
          read_at: "2026-11-15T01:02:00Z",
          needs_reply: true,
          reply_state: "waiting",
          created_at: "2026-11-15T01:01:00Z",
        },
        {
          seq: 3,
          sender_role: "coordinator",
          body: "updated",
          read: true,
          read_state: "read",
          read_at: "2026-11-15T01:04:00Z",
          created_at: "2026-11-15T01:03:00Z",
        },
      ],
    );
    expect(mergedMessages.map((m) => [m.seq, m.read_state, m.reply_state])).toEqual([
      [1, "read", "waiting"],
      [3, "read", undefined],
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

  it("maps round status, started_by, every next_refused reason, and per-round changed files", () => {
    const base = { ordinal: 1, worker_id: "job-1", created_at: "2026-11-15T01:00:00Z" };
    expect(workerRoundStatusLabel(base)).toBeUndefined();
    expect(workerRoundStatusLabel({ ...base, status: "running" })).toBe("Running");
    expect(workerRoundStatusLabel({ ...base, status: "complete" })).toBe("Complete");
    expect(
      workerRoundStatusLabel({
        ...base,
        status: "complete",
        result: { completion_report: { leg_status: COMPLETION_LEG_STATUS.COMPLETE } },
      }),
    ).toBe("Complete");
    expect(
      workerRoundStatusLabel({
        ...base,
        status: "complete",
        result: { completion_report: { leg_status: COMPLETION_LEG_STATUS.PARTIAL } },
      }),
    ).toBe("Partial");
    expect(
      workerRoundStatusLabel({
        ...base,
        status: "complete",
        result: { completion_report: { leg_status: COMPLETION_LEG_STATUS.BLOCKED } },
      }),
    ).toBe("Blocked");

    expect(workerRoundStartedByLabel(undefined)).toBeUndefined();
    expect(workerRoundStartedByLabel(WORKER_ROUND_STARTED_BY.DISPATCH)).toBeUndefined();
    expect(workerRoundStartedByLabel(WORKER_ROUND_STARTED_BY.INSTRUCTION)).toBeUndefined();
    expect(workerRoundStartedByLabel(WORKER_ROUND_STARTED_BY.CONTINUATION)).toBe("Continued on its own");

    expect(workerRoundNextRefusedLabel(base)).toBeUndefined();
    expect(workerRoundNextRefusedLabel({ ...base, next_refused: "write_overlap" })).toBeUndefined();
    expect(
      workerRoundNextRefusedLabel({
        ...base,
        next_refused: "write_overlap",
        next_refused_reason: "No next round · write paths overlap with active worker alpha",
      }),
    ).toBe("No next round · write paths overlap with active worker alpha");

    expect(workerRoundChangedFiles(base)).toBeUndefined();
    expect(workerRoundChangedFiles({ ...base, result: { change_report: {} } })).toBeUndefined();
    expect(
      workerRoundChangedFiles({
        ...base,
        result: { change_report: { changed: { files: 4, deleted: 0, directories: 0, sample: ["a.go", "b.go"], omitted: 2 } } },
      }),
    ).toEqual({ paths: ["a.go", "b.go"], omitted: 2 });
    expect(
      workerRoundChangedFiles({
        ...base,
        result: {
          change_report: {
            changed_paths: ["1.go", "2.go", "3.go", "4.go", "5.go", "6.go"],
          },
        },
      }),
    ).toEqual({ paths: ["1.go", "2.go", "3.go", "4.go", "5.go"], omitted: 1 });
  });
});
