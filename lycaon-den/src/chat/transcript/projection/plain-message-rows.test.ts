import { createEffect, createRoot, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { Message } from "../../../api/types.ts";
import { contiguousWindowRows } from "../layout/transcript-window.ts";
import { createAppStore } from "../../../store/app-state.ts";
import {
  presentedTranscriptMessages,
  transcriptMessageSnapshot,
} from "./plain-message-rows.ts";

function message(id: string, ord: number): Message {
  return {
    id,
    ord,
    seq: ord,
    role: "assistant",
    origin: "model",
    authority: "none",
    trust_tier: "trusted",
    content: id,
    created_at: "2026-01-01T00:00:00Z",
  };
}

describe("transcript message snapshots", () => {
  it("keeps unchanged rows stable across edits, appends and session reset", () => {
    const first = message("first", 1);
    const second = message("second", 2);
    const store = createAppStore();
    store.actions.installTranscriptBaseline("session", [first, second], 2);
    flush();
    const observed = vi.fn<(rows: Message[]) => void>();
    const dispose = createRoot((dispose) => {
      createEffect(() => transcriptMessageSnapshot(store), observed);
      return dispose;
    });
    try {
      flush();
      expect(observed).toHaveBeenCalledTimes(1);
      const initial = observed.mock.calls[0]![0];
      expect(initial.map(row => row.id)).toEqual(["first", "second"]);

      const replacement = { ...second, content: "replacement", seq: 3 };
      store.actions.upsertMessage(replacement);
      flush();
      expect(observed).toHaveBeenCalledTimes(2);
      const edited = observed.mock.calls[1]![0];
      expect(edited).not.toBe(initial);
      expect(edited[0]).toBe(initial[0]);
      expect(edited[1]?.content).toBe("replacement");
      expect(initial[1]?.content).toBe("second");

      store.actions.upsertMessage({ ...message("third", 3), seq: 4 });
      flush();
      expect(observed).toHaveBeenCalledTimes(3);
      expect(observed.mock.calls[2]![0].map(row => row.id)).toEqual(["first", "second", "third"]);

      store.actions.resetChatForSessionSwitch();
      flush();
      expect(observed).toHaveBeenCalledTimes(4);
      expect(observed.mock.calls[3]![0]).toEqual([]);
    } finally {
      dispose();
    }
  });

  it("unwraps the materialized contiguous window before a live-tail gap via the chat-view presentation path", () => {
    const first = message("first", 1);
    const second = message("second", 2);
    const tail = message("tail", 100);
    const store = createAppStore();
    store.actions.installTranscriptBaseline("session", [tail], 100, {
      hasMoreBefore: true,
      bounds: { firstOrd: 1, lastOrd: 100 },
    });
    const applied = store.actions.loadTranscriptPage(
      { edge: "seek", afterOrd: 0 },
      {
        messages: [first, second],
        watermark: 100,
        turn_clocks: {},
        turn_loads: {},
        after_cursor: "newer",
      },
    );
    expect(applied).toBe(true);
    expect(store.state.transcript.hasTailGap).toBe(true);

    const gappedRows = contiguousWindowRows(store.state.transcript);
    const result = presentedTranscriptMessages(store);
    expect(gappedRows[0]).not.toBe(first);
    expect(result).not.toBe(gappedRows);
    expect(result).toHaveLength(2);
    expect(result[0]).toBe(first);
    expect(result[1]).toBe(second);
  });
});
