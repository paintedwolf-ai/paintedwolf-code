import { IDBFactory } from "fake-indexeddb";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import type { EditorDocument } from "../../api/types.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { memoryDocumentOutbox } from "../../test/memory-document-outbox.ts";
import type { PendingDocumentFormat } from "./document-format.ts";
import {
  DocumentStorageError,
  documentOutbox,
  type PendingDocumentUpdate,
  type ReplicaCheckpoint,
} from "./document-outbox.ts";

vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: () => false }));

function confirmedDoc(documentId: string, projectId = "proj-1", revision = 1): EditorDocument {
  return new DocumentFixture("hello", {
    id: documentId,
    project_id: projectId,
    root_id: "root-1",
    file_id: `file-${documentId}`,
    path: `${documentId}.md`,
    revision,
  }).snapshot();
}

function makeCheckpoint(
  documentId: string,
  clientId: string,
  overrides: Partial<ReplicaCheckpoint> = {},
): ReplicaCheckpoint {
  const confirmed = confirmedDoc(documentId);
  return {
    kind: "checkpoint",
    documentId,
    projectId: confirmed.project_id,
    rootId: confirmed.root_id,
    fileId: confirmed.file_id,
    path: confirmed.path,
    clientId,
    epoch: 1,
    state: "AA==",
    replicaId: 1,
    incarnation: "inc-1",
    confirmed,
    synchronized: false,
    pendingOperations: [],
    ...overrides,
  };
}

function makeUpdate(
  documentId: string,
  clientId: string,
  operationId: string,
  overrides: Partial<PendingDocumentUpdate> = {},
): PendingDocumentUpdate {
  return {
    kind: "update",
    documentId,
    projectId: "proj-1",
    rootId: "root-1",
    fileId: `file-${documentId}`,
    path: `${documentId}.md`,
    clientId,
    replicaId: 1,
    epoch: 1,
    operationId,
    update: "AQID",
    acknowledged: false,
    sequence: 1,
    sessionId: "",
    ...overrides,
  };
}

function makeFormat(
  documentId: string,
  clientId: string,
  operationId: string,
  overrides: Partial<PendingDocumentFormat> = {},
): PendingDocumentFormat {
  return {
    kind: "format",
    documentId,
    projectId: "proj-1",
    rootId: "root-1",
    fileId: `file-${documentId}`,
    path: `${documentId}.md`,
    clientId,
    operationId,
    eol: "lf",
    mixedEol: false,
    sessionId: "",
    createdAt: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

beforeAll(() => {
  vi.stubGlobal("indexedDB", new IDBFactory());
});

afterAll(() => {
  vi.unstubAllGlobals();
});

describe.each([
  { store: "browser", open: documentOutbox },
  { store: "memory", open: () => memoryDocumentOutbox() },
])("$store document outbox commit", ({ store, open }) => {
  it("settles only the committed document and counts it synchronized once no other record remains", async () => {
    const outbox = open();
    const formatted = `doc-${store}-formatted`;
    const unrelated = `doc-${store}-unrelated`;
    const format = makeFormat(formatted, "client-a", "fmt-1");
    await outbox.commit([makeCheckpoint(formatted, "client-a"), format]);
    await outbox.commit([makeCheckpoint(unrelated, "client-a")]);

    await outbox.commit([], [format]);
    expect(await outbox.read(formatted)).toMatchObject([{ kind: "checkpoint", synchronized: true }]);
    expect((await outbox.inspect(formatted))?.synchronized).toBe(true);
    expect(await outbox.read(unrelated)).toMatchObject([{ kind: "checkpoint", synchronized: false }]);
    expect((await outbox.inspect(unrelated))?.synchronized).toBe(false);

    const acknowledged = makeUpdate(formatted, "client-a", "op-1", { acknowledged: true });
    await outbox.commit([acknowledged]);
    expect((await outbox.inspect(formatted))?.synchronized).toBe(false);
    expect((await outbox.inspect(unrelated))?.synchronized).toBe(false);
    await outbox.commit([], [acknowledged]);
    expect((await outbox.inspect(formatted))?.synchronized).toBe(true);
  });
});

describe("browser document outbox atomic retirement", () => {
  it("retires all unchanged records and clears inventory when nothing survives", async () => {
    const outbox = documentOutbox();
    const docId = "doc-browser-unchanged";
    const cp = makeCheckpoint(docId, "client-a", { pendingOperations: ["op-1"] });
    const upd = makeUpdate(docId, "client-a", "op-1");

    await outbox.commit([cp, upd], [], {
      document: { documentId: docId },
      clientId: "client-a",
      retained: true,
    });
    expect((await outbox.inspect(docId))?.retainedClients).toEqual(["client-a"]);
    expect((await outbox.list("proj-1")).some((entry) => entry.documentId === docId)).toBe(true);

    const remaining = await outbox.retireUnchanged(docId, [cp, upd]);
    expect(remaining).toBe(0);
    expect(await outbox.read(docId)).toEqual([]);
    expect(await outbox.inspect(docId)).toBeUndefined();
  });

  it("preserves same-ID rewritten records and unrelated successors while retiring exact matches", async () => {
    const outbox = documentOutbox();
    const docId = "doc-browser-rewrite";
    const cp = makeCheckpoint(docId, "client-a", { pendingOperations: ["op-1"] });
    const observedUpdate = makeUpdate(docId, "client-a", "op-1", { epoch: 1, update: "AQ==" });
    const rewrittenUpdate = makeUpdate(docId, "client-a", "op-1", { epoch: 2, update: "Ag==" });
    const successor = makeUpdate(docId, "client-b", "op-2", { update: "Aw==" });

    await outbox.commit([cp, observedUpdate], [], {
      document: { documentId: docId },
      clientId: "client-a",
      retained: true,
    });
    // Rewrite same key and add an independent successor before retirement.
    await outbox.commit([rewrittenUpdate, successor]);

    const remaining = await outbox.retireUnchanged(docId, [cp, observedUpdate]);
    expect(remaining).toBe(2);

    const surviving = await outbox.read(docId);
    expect(surviving).toHaveLength(2);
    expect(surviving).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ clientId: "client-a", operationId: "op-1", epoch: 2, update: "Ag==" }),
        expect.objectContaining({ clientId: "client-b", operationId: "op-2", update: "Aw==" }),
      ]),
    );

    const entry = await outbox.inspect(docId);
    expect(entry).toBeDefined();
    expect(entry?.retainedClients).toEqual([]);
    expect(entry?.synchronized).toBe(false);
  });

  it("marks surviving checkpoint synchronized only when a matching format record is actually retired", async () => {
    const outbox = documentOutbox();
    const docId = "doc-browser-format";
    const cp = makeCheckpoint(docId, "client-a", { pendingOperations: [], synchronized: false });
    const fmt = makeFormat(docId, "client-a", "fmt-1");
    const staleFmt = makeFormat(docId, "client-a", "fmt-1", { eol: "crlf" });

    await outbox.commit([cp, fmt], [], {
      document: { documentId: docId },
      clientId: "client-a",
      retained: true,
    });

    // Mismatched format expectation must not remove the format or mark checkpoint synchronized.
    expect(await outbox.retireUnchanged(docId, [staleFmt])).toBe(2);
    const afterMismatch = await outbox.read(docId);
    expect(afterMismatch).toHaveLength(2);
    expect(afterMismatch.find((r) => r.kind === "checkpoint")).toMatchObject({ synchronized: false });

    // Exact format match removes format and updates surviving checkpoint + inventory synchronized flag.
    expect(await outbox.retireUnchanged(docId, [fmt])).toBe(1);
    const afterMatch = await outbox.read(docId);
    expect(afterMatch).toHaveLength(1);
    expect(afterMatch[0]).toMatchObject({ kind: "checkpoint", synchronized: true });
    expect((await outbox.inspect(docId))?.synchronized).toBe(true);
    expect((await outbox.inspect(docId))?.retainedClients).toEqual(["client-a"]);
  });

  it("rejects mixed-document retirement without removing stored records", async () => {
    const outbox = documentOutbox();
    const docId = "doc-browser-mixed";
    const upd = makeUpdate(docId, "client-a", "op-1");
    const foreign = makeUpdate("doc-browser-other", "client-a", "op-foreign");

    await outbox.put(upd);
    await expect(outbox.retireUnchanged(docId, [upd, foreign])).rejects.toBeInstanceOf(DocumentStorageError);
    expect(await outbox.read(docId)).toHaveLength(1);

    await outbox.remove(upd);
    expect(await outbox.read(docId)).toEqual([]);
  });

  it("matches native logical checkpoint behavior across update ACK and preserves authoritative address", async () => {
    const outbox = documentOutbox();
    const docId = "doc-browser-ack-address";
    const preAckCp = makeCheckpoint(docId, "client-a", {
      pendingOperations: ["op-1"],
      synchronized: false,
      path: "old.md",
    });
    const pendingUpd = makeUpdate(docId, "client-a", "op-1", {
      acknowledged: false,
      path: "old.md",
    });
    await outbox.commit([preAckCp, pendingUpd]);

    // Acknowledge the update with a newer path so inventory adopts the authoritative path.
    const ackedUpd = makeUpdate(docId, "client-a", "op-1", {
      acknowledged: true,
      path: "renamed.md",
    });
    await outbox.commit([ackedUpd]);

    // Stale pre-ACK checkpoint expectation must not delete the updated checkpoint.
    expect(await outbox.retireUnchanged(docId, [preAckCp])).toBe(2);

    // Retiring the acked update leaves the older-path checkpoint, while inventory keeps renamed.md.
    expect(await outbox.retireUnchanged(docId, [ackedUpd])).toBe(1);
    expect((await outbox.inspect(docId))?.path).toBe("renamed.md");

    // Fresh read returns the logical post-ACK checkpoint, which retires cleanly.
    const fresh = await outbox.read(docId);
    expect(fresh).toHaveLength(1);
    expect(fresh[0]).toMatchObject({ kind: "checkpoint", synchronized: true, pendingOperations: [] });
    expect(await outbox.retireUnchanged(docId, fresh)).toBe(0);
    expect(await outbox.inspect(docId)).toBeUndefined();
  });
});
