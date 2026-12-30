import { describe, expect, it } from "vitest";
import type { DisplayTranscriptItem } from "../transcript/projection/transcript-item-model.ts";
import { searchWorkerItem, workerItemHasExternalFind } from "./worker-item-find.ts";

const signal = new AbortController().signal;

describe("searchWorkerItem", () => {
  it("matches displayed text across non-tool worker transcript item kinds", async () => {
    const items: Array<{ item: DisplayTranscriptItem; query: string; wantMatches: number }> = [
      {
        item: { kind: "assistant", key: "a1", text: "Found alpha token", createdAt: "t" } as DisplayTranscriptItem,
        query: "alpha",
        wantMatches: 1,
      },
      {
        item: { kind: "blueprint_card", key: "b1", content: "Blueprint beta plan" } as DisplayTranscriptItem,
        query: "beta",
        wantMatches: 1,
      },
      {
        item: { kind: "host_notice", key: "h1", code: "notice_code", text: "Notice gamma text" },
        query: "gamma",
        wantMatches: 1,
      },
      {
        item: { kind: "workflow_boundary", key: "wb1", label: "Phase delta" },
        query: "delta",
        wantMatches: 1,
      },
      {
        item: {
          kind: "progress_update",
          key: "p1",
          initial: false,
          steps: [{ label: "Step epsilon", state: "pending" }],
          changes: [],
        },
        query: "epsilon",
        wantMatches: 1,
      },
      {
        item: {
          kind: "checkpoint",
          key: "c1",
          meta: { subject: "Approve zeta", causing_command: "run-zeta" },
        } as DisplayTranscriptItem,
        query: "zeta",
        wantMatches: 2,
      },
      {
        item: { kind: "turn_tail", key: "tt1" } as DisplayTranscriptItem,
        query: "anything",
        wantMatches: 0,
      },
      {
        item: { kind: "worker_file_edit", key: "wfe1" } as DisplayTranscriptItem,
        query: "anything",
        wantMatches: 0,
      },
    ];

    for (const { item, query, wantMatches } of items) {
      const { matches, incomplete } = await searchWorkerItem(item, "sess-1", query, false, signal);
      expect(incomplete).toBe(false);
      expect(matches).toHaveLength(wantMatches);
    }
    expect(workerItemHasExternalFind({ kind: "worker_file_edit", key: "wfe1" } as DisplayTranscriptItem)).toBe(true);
    expect(workerItemHasExternalFind({ kind: "turn_tail", key: "tt1" } as DisplayTranscriptItem)).toBe(false);
  });

  it("preserves the inner member toolCallId on folded command activity matches", async () => {
    const folded = {
      kind: "tool",
      key: "folded-1",
      part: {
        id: "outer-part",
        toolCallId: "outer-call",
        assistantMessageId: "a1",
        messageId: "m1",
        tool: "command",
        kind: "command",
        status: "completed",
        commandActivity: {
          fact: {
            id: "fact-1",
            group: "Running commands",
            headline_tier: 1,
            phase: "execute",
            label: "Run tests",
            subject: "outer",
            state: "completed",
            outcome: "Exited 0",
            execution_ids: [],
            spans: [],
          },
          members: [],
          calls: [
            {
              id: "inner-part",
              toolCallId: "inner-call",
              assistantMessageId: "a1",
              messageId: "m2",
              tool: "command",
              kind: "command",
              status: "completed",
              resultText: "unique inner needle token",
            },
          ],
          receiptScopes: [],
        },
      },
    } as unknown as DisplayTranscriptItem;

    const { matches } = await searchWorkerItem(folded, "sess-1", "unique inner needle", false, signal);
    expect(matches.length).toBeGreaterThan(0);
    expect(matches[0]?.toolCallId).toBe("inner-call");
  });
});
