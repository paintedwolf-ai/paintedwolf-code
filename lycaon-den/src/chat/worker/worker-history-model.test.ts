import { describe, expect, it } from "vitest";
import type { CompletionLegStatus, WorkerCompletionReport, WorkerStatus } from "../../api/types.ts";
import {
  allWorkerMessageReadStates,
  allWorkerMessageSenderRoles,
  allWorkerReplyStates,
  allWorkerRoundNextRefusals,
  allWorkerStatuses,
} from "../../api/enum-registries.ts";
import { COMPLETION_LEG_STATUS, WORKER_STATUS } from "../../api/vocab.generated.ts";
import { isCompletionLegStatusUnfinished } from "../../api/vocab-groups.generated.ts";
import {
  mergeWorkerHistoryMessages,
  mergeWorkerHistoryRounds,
  workerHistorySectionId,
  workerHistorySenderLabel,
  workerMessageReadStateLabel,
  workerReplyStateLabel,
  workerRoundDisposition,
  workerRoundNextLabel,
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

  it("tells every refusal apart, and still reads one it does not know as a stop", () => {
    const refusals = allWorkerRoundNextRefusals();
    const labels = refusals.map((next_refused) => workerRoundNextLabel({ next_refused }));
    const unknown = workerRoundNextLabel({ next_refused: "from_a_newer_host" as never });
    expect(unknown).toBeTruthy();
    expect(new Set([...labels, unknown]).size).toBe(refusals.length + 1);
    for (const label of labels) expect(label?.startsWith(unknown!)).toBe(true);
    expect(workerRoundNextLabel({})).toBeUndefined();
  });

  it("reads a finished round as complete only when its report is, and any other round as its job", () => {
    const label = (status: WorkerStatus, leg_status?: CompletionLegStatus) =>
      workerRoundStatusLabel({ status, result: leg_status ? { completion_report: { leg_status } as WorkerCompletionReport } : undefined });
    for (const leg of Object.values(COMPLETION_LEG_STATUS)) {
      for (const status of allWorkerStatuses()) {
        const readsAsItsJob = status !== WORKER_STATUS.COMPLETE || !isCompletionLegStatusUnfinished(leg);
        expect(label(status, leg) === label(status), `${status}/${leg}`).toBe(readsAsItsJob);
      }
    }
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
});
