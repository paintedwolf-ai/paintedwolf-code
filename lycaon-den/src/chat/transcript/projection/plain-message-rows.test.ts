import { createEffect, createRoot, createStore, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { Message } from "../../../api/types.ts";
import {
  contiguousWindowRows,
  emptyTranscriptWindow,
  type TranscriptWindow,
} from "../layout/transcript-window.ts";
import { plainMessageRows } from "./plain-message-rows.ts";

function message(id: string, ord: number): Message {
  return {
    id,
    ord,
    role: "assistant",
    origin: "model",
    authority: "none",
    trust_tier: "trusted",
    content: id,
    created_at: "2026-01-01T00:00:00Z",
  };
}

describe("plainMessageRows", () => {
  it("keeps unchanged row identities and subscribes to list length and slots", () => {
    const first = message("first", 1);
    const second = message("second", 2);
    const [rows, setRows] = createStore([first, second]);
    const observed = vi.fn<(rows: Message[]) => void>();
    const dispose = createRoot((dispose) => {
      createEffect(
        () => plainMessageRows(rows),
        (current) => {
          observed(current);
        },
      );
      return dispose;
    });
    try {
      flush();
      expect(observed).toHaveBeenCalledTimes(1);
      const initial = observed.mock.calls[0]![0];
      expect(initial).not.toBe(rows);
      expect(initial[0]).toBe(first);
      expect(initial[1]).toBe(second);

      const replacement = { ...second, content: "replacement" };
      setRows((draft) => {
        draft[1] = replacement;
      });
      flush();
      expect(observed).toHaveBeenCalledTimes(2);
      const edited = observed.mock.calls[1]![0];
      expect(edited).not.toBe(initial);
      expect(edited[0]).toBe(first);
      expect(edited[1]).toBe(replacement);
      expect(initial[1]).toBe(second);

      // In-place content edits leave the subscribed row slot unchanged.
      setRows((draft) => {
        draft[0]!.content = "in-place edit";
      });
      flush();
      expect(observed).toHaveBeenCalledTimes(2);

      const appended = message("third", 3);
      setRows((draft) => {
        draft.push(appended);
      });
      flush();
      expect(observed).toHaveBeenCalledTimes(3);
      expect(observed.mock.calls[2]![0][2]).toBe(appended);

      setRows((draft) => {
        draft.length = 1;
      });
      flush();
      expect(observed).toHaveBeenCalledTimes(4);
      expect(observed.mock.calls[3]![0]).toHaveLength(1);
    } finally {
      dispose();
    }
  });

  it("unwraps the materialized contiguous window before a live-tail gap", () => {
    const first = message("first", 1);
    const second = message("second", 2);
    const [window] = createStore<TranscriptWindow>({
      ...emptyTranscriptWindow(),
      pages: { "1:2": [first, second] },
      tail: [message("tail", 100)],
      hasTailGap: true,
    });
    const gappedRows = contiguousWindowRows(window);
    const result = plainMessageRows(gappedRows);
    expect(gappedRows[0]).not.toBe(first);
    expect(result).not.toBe(gappedRows);
    expect(result).toHaveLength(2);
    expect(result[0]).toBe(first);
    expect(result[1]).toBe(second);
  });
});
