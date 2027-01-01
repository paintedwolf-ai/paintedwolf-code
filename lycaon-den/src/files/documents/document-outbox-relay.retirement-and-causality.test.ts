// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { memoryDocumentOutbox } from "../../test/memory-document-outbox.ts";
import { DocumentReplica } from "./document-replica.ts";
import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { relayDocumentOutbox, startDocumentOutboxRelay } from "./document-outbox-relay.ts";
import type { PendingDocumentUpdate } from "./document-outbox.ts";

afterEach(() => {
  vi.useRealTimers();
});

describe("document outbox relay ownership and retirement", () => {
  it("relinquishes before replica.initialize when stopped or resident changes during recovery read", async () => {
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();
    const sync = vi.fn(host.sync);
    const submit = vi.fn(host.submit);
    const client = stubClient({
      syncEditorDocument: sync,
      submitEditorDocumentUpdate: submit,
      createEditorDocumentSnapshot: vi.fn(async () => host.snapshot()),
    });

    const initial = new DocumentReplica(host.snapshot(), () => client, () => {}, outbox);
    await initial.initialize();
    initial.replaceLocal("pending edit");
    await initial.close();

    for (const mode of ["stopped", "resident"] as const) {
      let isStopped = false;
      let isResident = false;
      const origRead = outbox.read.bind(outbox);
      let readCount = 0;
      const spy = vi.spyOn(outbox, "read").mockImplementation(async (docId, maxBytes) => {
        readCount++;
        const recs = await origRead(docId, maxBytes);
        if (readCount === 2) {
          if (mode === "stopped") isStopped = true;
          else isResident = true;
        }
        return recs;
      });
      sync.mockClear();
      submit.mockClear();
      await relayDocumentOutbox(
        host.wire.project_id,
        client,
        () => isResident,
        outbox,
        () => isStopped,
      );
      spy.mockRestore();
      expect(sync).not.toHaveBeenCalled();
      expect(submit).not.toHaveBeenCalled();
    }
  });

  it("keeps records that arrive while the edit of an ended document is delivered", async () => {
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();
    const client = stubClient({
      syncEditorDocument: host.sync,
      submitEditorDocumentUpdate: host.submit,
      createEditorDocumentSnapshot: vi.fn(async () => host.snapshot()),
    });

    const initial = new DocumentReplica(host.snapshot(), () => client, () => {}, outbox);
    await initial.initialize();
    initial.replaceLocal("stale edit");
    await initial.close();

    const preRecords = await outbox.read(host.wire.id);
    const staleUpdate = preRecords.find((r): r is PendingDocumentUpdate => r.kind === "update")!;
    const rewrittenSameId: PendingDocumentUpdate = {
      ...staleUpdate,
      epoch: staleUpdate.epoch + 1,
      update: "AQID",
    };
    const freshSuccessor: PendingDocumentUpdate = {
      kind: "update",
      documentId: host.wire.id,
      projectId: host.wire.project_id,
      rootId: host.wire.root_id,
      fileId: host.wire.file_id,
      path: host.wire.path,
      clientId: "independent-successor",
      replicaId: 999,
      epoch: 2,
      operationId: "fresh-op-1",
      update: "AA==",
      acknowledged: false,
      sequence: 1,
      sessionId: "",
    };

    const successor = new DocumentFixture("base", { id: "document-2" });
    const replace = vi.fn(async (_project: string, _id: string, request: { content: string }) => {
      // Both a brand-new successor record and a same-ID rewritten record arrive while the edit is delivered.
      await outbox.commit([rewrittenSameId, freshSuccessor]);
      return successor.replace(request.content);
    });
    const endedClient = stubClient({
      createEditorDocumentSnapshot: vi.fn(async () => { throw new LycaonApiError("Missing", 404, "editor_document_not_found"); }),
      openEditorDocument: vi.fn(async () => successor.snapshot()),
      replaceEditorDocument: replace,
      leaveEditorDocument: vi.fn(async () => undefined),
    });

    await relayDocumentOutbox(host.wire.project_id, endedClient, () => false, outbox, () => false);

    expect(successor.text.toString()).toBe("stale edit");
    const remaining = await outbox.read(host.wire.id);
    // The checkpoint read for the delivery was retired; both records that arrived during it survive.
    expect(remaining.some((r) => r.kind === "checkpoint")).toBe(false);
    expect(remaining.find((r) => r.kind === "update" && r.operationId === staleUpdate.operationId)).toEqual(rewrittenSameId);
    expect(remaining.find((r) => r.kind === "update" && r.operationId === "fresh-op-1")).toEqual(freshSuccessor);
  });

  it("atomically preserves same-ID rewrites at the deletion boundary, rejects mixed-doc retirement, and retries on storage failure", async () => {
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();
    const client = stubClient({
      syncEditorDocument: host.sync,
      submitEditorDocumentUpdate: host.submit,
      createEditorDocumentSnapshot: vi.fn(async () => host.snapshot()),
    });

    const initial = new DocumentReplica(host.snapshot(), () => client, () => {}, outbox);
    await initial.initialize();
    initial.replaceLocal("stale edit");
    await initial.close();

    const preRecords = await outbox.read(host.wire.id);
    const staleUpdate = preRecords.find((r): r is PendingDocumentUpdate => r.kind === "update")!;
    const foreignRecord: PendingDocumentUpdate = { ...staleUpdate, documentId: "other-doc" };
    await expect(outbox.retireUnchanged(host.wire.id, [staleUpdate, foreignRecord])).rejects.toThrow("one document");

    const successor = new DocumentFixture("base", { id: "document-2" });
    // Simulate a storage failure on first retirement attempt, then an intervening same-ID rewrite
    // right at the deletion boundary on retry.
    const origRetire = outbox.retireUnchanged.bind(outbox);
    let failOnce = true;
    const retireSpy = vi.spyOn(outbox, "retireUnchanged").mockImplementation(async (docId, expected) => {
      if (failOnce) {
        failOnce = false;
        throw new Error("transient storage failure");
      }
      // Intervening same-ID rewrite lands right before the atomic deletion transaction executes.
      await outbox.put({ ...staleUpdate, epoch: staleUpdate.epoch + 1, update: "AQID" });
      return origRetire(docId, expected);
    });

    const failingClient = stubClient({
      createEditorDocumentSnapshot: vi.fn(async () => {
        throw new LycaonApiError("Missing", 404, "editor_document_not_found");
      }),
      openEditorDocument: vi.fn(async () => successor.snapshot()),
      replaceEditorDocument: vi.fn(async (_project: string, _id: string, request: { content: string }) => successor.replace(request.content)),
      leaveEditorDocument: vi.fn(async () => undefined),
    });

    // First attempt fails storage retirement -> attempt state is preserved with backoff (not wiped).
    await relayDocumentOutbox(host.wire.project_id, failingClient, () => false, outbox, () => false);
    expect(retireSpy).toHaveBeenCalledTimes(1);
    expect((await outbox.read(host.wire.id)).length).toBeGreaterThanOrEqual(2);

    // Immediate retry with the same client respects backoff and does not re-attempt yet.
    await relayDocumentOutbox(host.wire.project_id, failingClient, () => false, outbox, () => false);
    expect(retireSpy).toHaveBeenCalledTimes(1);

    // After backoff expires (using a new client instance to bypass backoff cleanly), retry runs:
    const retryClient = stubClient({
      createEditorDocumentSnapshot: vi.fn(async () => {
        throw new LycaonApiError("Missing", 404, "editor_document_not_found");
      }),
      openEditorDocument: vi.fn(async () => successor.snapshot()),
      replaceEditorDocument: vi.fn(async (_project: string, _id: string, request: { content: string }) => successor.replace(request.content)),
      leaveEditorDocument: vi.fn(async () => undefined),
    });
    await relayDocumentOutbox(host.wire.project_id, retryClient, () => false, outbox, () => false);
    expect(retireSpy).toHaveBeenCalledTimes(2);
    const remaining = await outbox.read(host.wire.id);
    // Unchanged checkpoint was retired, while the rewritten same-ID update survived atomically.
    expect(remaining).toHaveLength(1);
    expect(remaining[0]).toMatchObject({ kind: "update", operationId: staleUpdate.operationId, update: "AQID" });
  });

  it("retries on schedule without manual wake and stops scheduling after disposal", async () => {
    vi.useFakeTimers();
    const calls = vi.fn(() => null);
    const stop = startDocumentOutboxRelay(calls, { replica: () => undefined, at: () => undefined });
    await vi.advanceTimersByTimeAsync(0);
    expect(calls).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(5_000);
    expect(calls).toHaveBeenCalledTimes(2);

    stop();
    await vi.advanceTimersByTimeAsync(20_000);
    expect(calls).toHaveBeenCalledTimes(2);
  });
});

describe("document replica causal batching and attribution", () => {
  it("preserves host commit order and per-session attribution for A -> B -> A edits and restore", async () => {
    const host = new DocumentFixture("");
    const outbox = memoryDocumentOutbox();
    const submitted: Array<{ op: string; session?: string; textAfter: string }> = [];
    let online = true;
    const client = stubClient({
      syncEditorDocument: host.sync,
      submitEditorDocumentUpdate: vi.fn(async (p, id, req) => {
        const res = await host.submit(p, id, req);
        submitted.push({ op: req.operation_id, session: req.session_id, textAfter: host.text.toString() });
        return res;
      }),
      createEditorDocumentSnapshot: async () => host.snapshot(),
    });

    let activeSession = "session-A";
    const replica = new DocumentReplica(
      host.snapshot(),
      () => (online ? client : null),
      () => {},
      outbox,
      () => ({ sessionId: activeSession }),
    );
    await replica.initialize();

    // Go offline so A -> B -> A edits persist unattempted before close/restore.
    online = false;
    activeSession = "session-A";
    replica.replaceLocal("A");
    activeSession = "session-B";
    replica.replaceLocal("AB");
    activeSession = "session-A";
    replica.replaceLocal("ABA");
    await replica.close();

    // Stored updates remain 3 distinct causal records (even when read in reverse storage order).
    const stored = await outbox.read(host.wire.id);
    const updates = stored.filter((r) => r.kind === "update");
    expect(updates).toHaveLength(3);

    online = true;
    const restored = new DocumentReplica(host.snapshot(), () => client, () => {}, outbox);
    await restored.initialize([...stored].reverse());
    await restored.flush();

    expect(host.text.toString()).toBe("ABA");
    expect(submitted.map((s) => ({ session: s.session, textAfter: s.textAfter }))).toEqual([
      { session: "session-A", textAfter: "A" },
      { session: "session-B", textAfter: "AB" },
      { session: "session-A", textAfter: "ABA" },
    ]);
    // No duplicate operations or leftover pending records.
    expect(new Set(submitted.map((s) => s.op)).size).toBe(3);
    expect(restored.pendingCount).toBe(0);
    await restored.close();
  });

  it("still merges contiguous A -> A edits while respecting attempted boundaries", async () => {
    const host = new DocumentFixture("");
    const outbox = memoryDocumentOutbox();
    let failFirst = true;
    const submitted: Array<{ op: string; session?: string; textAfter: string }> = [];
    const client = stubClient({
      syncEditorDocument: host.sync,
      submitEditorDocumentUpdate: vi.fn(async (p, id, req) => {
        if (failFirst) {
          failFirst = false;
          throw new Error("transient network error");
        }
        const res = await host.submit(p, id, req);
        submitted.push({ op: req.operation_id, session: req.session_id, textAfter: host.text.toString() });
        return res;
      }),
      createEditorDocumentSnapshot: async () => host.snapshot(),
    });

    const replica = new DocumentReplica(
      host.snapshot(),
      () => client,
      () => {},
      outbox,
      () => ({ sessionId: "session-A" }),
    );
    await replica.initialize();

    // Contiguous A1 + A2 merge before first attempt.
    replica.replaceLocal("A1");
    replica.replaceLocal("A1A2");
    await expect(replica.flush()).rejects.toThrow("transient network error");

    // Subsequent contiguous A3 + A4 merge with each other, NOT with the already-attempted A1A2.
    replica.replaceLocal("A1A2A3");
    replica.replaceLocal("A1A2A3A4");
    await replica.flush();

    expect(host.text.toString()).toBe("A1A2A3A4");
    expect(submitted.map((s) => ({ session: s.session, textAfter: s.textAfter }))).toEqual([
      { session: "session-A", textAfter: "A1A2" },
      { session: "session-A", textAfter: "A1A2A3A4" },
    ]);
    await replica.close();
  });

  it("replaces the checkpoint atomically when retiring refused updates so a crash cannot resurrect refused text", async () => {
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();
    let refuse = false;
    const client = stubClient({
      syncEditorDocument: host.sync,
      submitEditorDocumentUpdate: vi.fn(async (p, id, req) => {
        if (refuse) throw new LycaonApiError("too large", 413, API_ERROR_CODE.SOURCE_CONTENT_TOO_LARGE);
        return host.submit(p, id, req);
      }),
      createEditorDocumentSnapshot: async () => host.snapshot(),
    });

    const replica = new DocumentReplica(host.snapshot(), () => client, () => {}, outbox);
    await replica.initialize();
    replica.replaceLocal("refused text");
    await replica.preserve({ checkpoint: true });

    let crashSnapshot: Awaited<ReturnType<typeof outbox.read>> | undefined;
    const origCommit = outbox.commit.bind(outbox);
    vi.spyOn(outbox, "commit").mockImplementation(async (entries, remove, retention) => {
      await origCommit(entries, remove, retention);
      if (refuse && (remove ?? []).some((r) => r.kind === "update") && !crashSnapshot) {
        crashSnapshot = await outbox.read(host.wire.id);
      }
    });

    refuse = true;
    await replica.flush();
    await replica.preserve();
    expect(crashSnapshot).toBeDefined();

    // Recover a new replica from the exact outbox state immediately after the refusal commit.
    const crashOutbox = memoryDocumentOutbox();
    await crashOutbox.commit(crashSnapshot!);
    const recovered = new DocumentReplica(host.snapshot(), () => client, () => {}, crashOutbox);
    await recovered.initialize();
    expect(recovered.currentText).toBe("base");
    await recovered.close();
    await replica.close();
  });
});
