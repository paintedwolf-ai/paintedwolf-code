import { describe, expect, it } from "vitest";
import {
  allWorkerInstructionStatuses,
  allWorkerMessageReadStates,
  allWorkerMessageSenderRoles,
  allWorkerReplyStates,
} from "../../api/enum-registries.ts";
import {
  mergeWorkerHistoryMessages,
  mergeWorkerHistoryRounds,
  workerHistorySectionId,
  workerHistorySenderLabel,
  workerInstructionStatusLabel,
  workerMessageReadStatePresentation,
  workerReplyStatePresentation,
  workerRoundDisposition,
  type WorkerMessageBadge,
} from "./worker-history-model.ts";

describe("worker-history-model", () => {
  it("maps every generated sender role, instruction status, read state, and reply state to its label and tone", () => {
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

    const instructionLabels: Record<string, string> = {
      queued: "Queued",
    };
    expect(allWorkerInstructionStatuses()).toEqual(["queued"]);
    for (const status of allWorkerInstructionStatuses()) {
      expect(workerInstructionStatusLabel(status)).toBe(instructionLabels[status]);
    }

    const readStates: Record<string, WorkerMessageBadge> = {
      read: { label: "Read", tone: "muted" },
      unread: { label: "Unread", tone: "neutral" },
      blocked: { label: "Could not be shown", tone: "warning" },
    };
    for (const state of allWorkerMessageReadStates()) {
      expect(workerMessageReadStatePresentation(state)).toEqual(readStates[state]);
    }

    const replyStates: Record<string, WorkerMessageBadge> = {
      waiting: { label: "Waiting for a reply", tone: "warning" },
      answered: { label: "Answered", tone: "muted" },
      ended: { label: "Ended", tone: "muted" },
    };
    for (const state of allWorkerReplyStates()) {
      expect(workerReplyStatePresentation(state)).toEqual(replyStates[state]);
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
          instruction_status: "queued",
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
