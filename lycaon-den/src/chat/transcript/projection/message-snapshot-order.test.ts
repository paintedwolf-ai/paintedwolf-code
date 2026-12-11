import { afterEach, describe, expect, it } from "vitest";

import type { Message } from "../../../api/types.ts";
import { createAppStore } from "../../../store/app-state.ts";
import { readHostCorpusMessages } from "../../../test/host-corpus.ts";
import {
  cancelWorkerTranscriptCoalesce,
  flushWorkerTranscriptCoalesce,
  queueWorkerTranscriptPatch,
  workerTranscriptRowsForDisplay,
} from "../../worker/worker-transcript-coalesce.ts";
import { upsertMessageRow } from "./message-row.ts";

afterEach(() => cancelWorkerTranscriptCoalesce());

/**
 * One row's durable writes as they can arrive: the row at seq n, an unchanged rewrite at
 * n + 2, then a delayed, different write at n + 1 that the n + 2 write superseded.
 */
function deliveries(row: Message): { newest: Message; sequence: Message[] } {
  const seq = row.seq && row.seq > 0 ? row.seq : 1;
  const newest = { ...row, seq: seq + 2 };
  const superseded = { ...row, content: `${row.content}+`, seq: seq + 1 };
  return { newest, sequence: [{ ...row, seq }, newest, superseded] };
}

const rows = readHostCorpusMessages();

describe("message snapshot order across equality", () => {
  it("keeps the newest snapshot in a row list", () => {
    expect(rows.length).toBeGreaterThan(0);
    for (const row of rows) {
      const { newest, sequence } = deliveries(row);
      let list: Message[] = [];
      for (const snapshot of sequence) list = upsertMessageRow(list, snapshot);
      expect(list, row.id).toEqual([newest]);
    }
  });

  it("keeps the newest snapshot in the session transcript", () => {
    for (const row of rows) {
      const { newest, sequence } = deliveries(row);
      const [first, ...later] = sequence;
      const store = createAppStore();
      store.actions.installTranscriptBaseline("session", [first!], first!.seq!);
      for (const snapshot of later) store.actions.upsertMessage(snapshot);
      expect(store.state.messages.find(m => m.id === row.id), row.id).toEqual(newest);
    }
  });

  it("keeps the newest snapshot in a worker transcript", () => {
    for (const row of rows) {
      const { newest, sequence } = deliveries(row);
      const store = createAppStore();
      for (const snapshot of sequence) store.actions.applyWorkerTranscriptRows("worker", [snapshot]);
      expect(store.state.workerTranscripts["worker"]?.rows, row.id).toEqual([newest]);
    }
  });

  it("keeps the newest snapshot through worker patch coalescing", () => {
    for (const row of rows) {
      const { newest, sequence } = deliveries(row);
      const pending = createAppStore();
      for (const snapshot of sequence) queueWorkerTranscriptPatch(pending, "worker", snapshot);
      expect(workerTranscriptRowsForDisplay(pending, "worker"), row.id).toEqual([newest]);
      flushWorkerTranscriptCoalesce(pending);

      const settled = createAppStore();
      for (const snapshot of sequence) {
        queueWorkerTranscriptPatch(settled, "worker", snapshot);
        flushWorkerTranscriptCoalesce(settled);
      }
      expect(settled.state.workerTranscripts["worker"]?.rows, row.id).toEqual([newest]);
    }
  });
});
