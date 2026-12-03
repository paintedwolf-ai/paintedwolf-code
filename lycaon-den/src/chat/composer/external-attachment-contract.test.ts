// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { AttachmentUploadResponse } from "../../api/types.ts";
import { mockAttachmentCapabilities } from "../../api/mocks/fixtures.ts";
import { setPreflightReport } from "../../platform/persistence/preflight-report.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { ingestDropClassification } from "./add-to-chat.ts";
import {
  pendingAttachmentsForSession,
  resetComposerAttachmentsForTests,
} from "./composer-attachment-store.ts";
import {
  ensureComposerDocument,
  resetComposerDocumentStoreForTests,
  stageComposerMutation,
} from "./composer-document-store.ts";
import { resetComposerDraftsForTests, setComposerDraft } from "./composer-drafts.ts";
import { sameComposerAttachment, type ComposerPendingAttachment } from "./composer-attachments.ts";
import { promptPartsFromPendingAttachments } from "./prompt-parts.ts";
import type { SharedComposerDocument } from "./shared-composer-document.ts";

const nativeStore = vi.hoisted(() => ({
  documents: new Map<string, SharedComposerDocument>(),
  invocations: [] as Array<{ command: string; payload: string }>,
}));

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  isTauriRuntime: () => true,
}));

vi.mock("../../platform/files/external-attachment-import.ts", () => ({
  importExternalAttachment: vi.fn(),
}));

vi.mock("../../platform/files/read-path-bytes.ts", () => ({
  readPathBytes: vi.fn(),
  importPathKind: vi.fn(),
}));

vi.mock("@tauri-apps/api/core", () => ({
  invoke: vi.fn(async (command: string, args: Record<string, unknown>) => {
    // Round-trip through JSON to mirror the real Tauri IPC wire boundary.
    const serialized = JSON.stringify(args);
    nativeStore.invocations.push({ command, payload: serialized });
    const parsed = JSON.parse(serialized) as Record<string, unknown>;
    if (command === "resolve_shared_composer_document") {
      const seed = parsed.seed as {
        projectId: string;
        sessionId: string;
        draft: string;
        attachments: ComposerPendingAttachment[];
      };
      const key = `${seed.projectId}\0${seed.sessionId}`;
      const existing = nativeStore.documents.get(key);
      if (existing) return structuredClone(existing);
      const created: SharedComposerDocument = {
        ...seed,
        revision: 1,
      };
      nativeStore.documents.set(key, created);
      return structuredClone(created);
    }
    if (command === "apply_shared_composer_document_mutation") {
      const seed = parsed.seed as {
        projectId: string;
        sessionId: string;
        draft: string;
        attachments: ComposerPendingAttachment[];
      };
      const additions = parsed.attachments as ComposerPendingAttachment[];
      const draftPrefill = parsed.draftPrefill as string | undefined;
      const key = `${seed.projectId}\0${seed.sessionId}`;
      const base = nativeStore.documents.get(key) ?? { ...seed, revision: 1 };
      const merged = [...base.attachments];
      for (const att of additions) {
        if (!merged.some((existing) => sameComposerAttachment(existing, att))) {
          merged.push(att);
        }
      }
      const next: SharedComposerDocument = {
        ...base,
        attachments: merged,
        draft: base.draft.trim() || !draftPrefill ? base.draft : draftPrefill,
        revision: base.revision + 1,
      };
      nativeStore.documents.set(key, next);
      return structuredClone(next);
    }
    return undefined;
  }),
}));

import { importExternalAttachment } from "../../platform/files/external-attachment-import.ts";
import { readPathBytes } from "../../platform/files/read-path-bytes.ts";

const PPTX_MIME =
  "application/vnd.openxmlformats-officedocument.presentationml.presentation";
const destination = { projectId: "project-1", sessionId: "session-1" };
const upload = vi.fn();

beforeEach(() => {
  localStorage.clear();
  nativeStore.documents.clear();
  nativeStore.invocations.length = 0;
  resetAppStateSnapshotForTests();
  resetComposerAttachmentsForTests();
  resetComposerDraftsForTests();
  resetComposerDocumentStoreForTests();
  vi.mocked(importExternalAttachment).mockReset();
  vi.mocked(readPathBytes).mockReset();
  upload.mockReset();
  setLycaonClientForTest(stubClient({ uploadAttachment: upload }));
  setPreflightReport({
    overall: "ok",
    probes: [],
    attachment_capabilities: mockAttachmentCapabilities,
  });
});

describe("desktop external attachment contract", () => {
  it("stages an external PPTX pair into an existing chat, survives reopen, and builds expected prompt parts", async () => {
    const blobId = "a".repeat(64);
    vi.mocked(importExternalAttachment).mockResolvedValue({
      blob_id: blobId,
      filename: "deck.pptx",
      mime: PPTX_MIME,
      kind: "document",
      bytes: 505680,
    } satisfies AttachmentUploadResponse);

    setComposerDraft(destination.sessionId, "Summarize the slides");
    const result = await ingestDropClassification(
      { kind: "external-file", absolutePath: "/outside/slides/deck.pptx" },
      destination,
      [],
    );
    expect(result).toEqual({ ok: true });

    const staged = pendingAttachmentsForSession(destination.sessionId);
    expect(staged).toMatchObject([
      {
        kind: "document",
        blobId,
        name: "deck.pptx",
        mime: PPTX_MIME,
        byteLength: 505680,
        importedCopy: true,
      },
      {
        kind: "external-file",
        projectId: "project-1",
        path: "/outside/slides/deck.pptx",
        name: "deck.pptx",
        mediaType: PPTX_MIME,
      },
    ]);

    // Verify the serialized IPC payload carries both halves with expected wire kinds.
    const mutationCall = nativeStore.invocations.find(
      (entry) => entry.command === "apply_shared_composer_document_mutation",
    );
    expect(mutationCall).toBeDefined();
    const wire = JSON.parse(mutationCall!.payload);
    expect(wire.attachments.map((a: { kind: string }) => a.kind)).toEqual([
      "document",
      "external-file",
    ]);

    // Simulate reopening the desktop chat from the shared native document.
    resetComposerAttachmentsForTests();
    resetComposerDraftsForTests();
    resetComposerDocumentStoreForTests();
    await ensureComposerDocument(destination);

    const restored = pendingAttachmentsForSession(destination.sessionId);
    expect(restored).toHaveLength(2);
    expect(promptPartsFromPendingAttachments(restored)).toEqual({
      attachments: [{ blob_id: blobId }],
      references: [
        {
          kind: "external-file",
          project_id: "project-1",
          path: "/outside/slides/deck.pptx",
        },
      ],
      secrets: [],
    });
  });

  it("stages an external folder as a reference and preserves it across reopen", async () => {
    const result = await ingestDropClassification(
      { kind: "external-folder", absolutePath: "/outside/reference-pack" },
      destination,
      [],
    );
    expect(result).toEqual({ ok: true });

    resetComposerAttachmentsForTests();
    resetComposerDocumentStoreForTests();
    await ensureComposerDocument(destination);

    const restored = pendingAttachmentsForSession(destination.sessionId);
    expect(restored).toMatchObject([
      {
        kind: "external-folder",
        projectId: "project-1",
        path: "/outside/reference-pack",
        name: "reference-pack",
      },
    ]);
    expect(promptPartsFromPendingAttachments(restored)).toEqual({
      attachments: [],
      references: [
        {
          kind: "external-folder",
          project_id: "project-1",
          path: "/outside/reference-pack",
        },
      ],
      secrets: [],
    });
  });

  it("refuses a cross-project document-plus-external-file mutation atomically", async () => {
    const result = await stageComposerMutation(destination, [
      {
        id: "doc-cross",
        kind: "document",
        name: "deck.pptx",
        mime: PPTX_MIME,
        blobId: "b".repeat(64),
        byteLength: 512,
        importedCopy: true,
      },
      {
        id: "ext-cross",
        kind: "external-file",
        name: "deck.pptx",
        projectId: "project-other",
        path: "/outside/deck.pptx",
        mediaType: PPTX_MIME,
      },
    ]);

    expect(result).toEqual({
      ok: false,
      reason: "Choose a chat in the same project as this reference.",
    });
    expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([]);
    expect(nativeStore.documents.size).toBe(0);
  });

  it("deduplicates both halves of an external PPTX pair and external folder on retry", async () => {
    const blobId = "c".repeat(64);
    vi.mocked(importExternalAttachment).mockResolvedValue({
      blob_id: blobId,
      filename: "deck.pptx",
      mime: PPTX_MIME,
      kind: "document",
      bytes: 505680,
    } satisfies AttachmentUploadResponse);

    await ingestDropClassification(
      { kind: "external-file", absolutePath: "/outside/deck.pptx" },
      destination,
      [],
    );
    await ingestDropClassification(
      { kind: "external-file", absolutePath: "/outside/deck.pptx" },
      destination,
      [],
    );
    await ingestDropClassification(
      { kind: "external-folder", absolutePath: "/outside/folder" },
      destination,
      [],
    );
    await ingestDropClassification(
      { kind: "external-folder", absolutePath: "/outside/folder" },
      destination,
      [],
    );

    const staged = pendingAttachmentsForSession(destination.sessionId);
    expect(staged).toHaveLength(3);
    expect(staged.map((a) => a.kind)).toEqual([
      "document",
      "external-file",
      "external-folder",
    ]);
  });

  it("deduplicates both halves of a projected repo document pair on retry", async () => {
    vi.mocked(readPathBytes).mockResolvedValue(new Uint8Array([1, 2, 3]));
    upload.mockResolvedValue({
      blob_id: "d".repeat(64),
      filename: "deck.pptx",
      mime: PPTX_MIME,
      kind: "document",
      bytes: 3,
    } satisfies AttachmentUploadResponse);

    const drop = {
      kind: "projected-file" as const,
      projectId: "project-1",
      rootId: "root-1",
      path: "docs/deck.pptx",
      absolutePath: "/repo/docs/deck.pptx",
    };
    await ingestDropClassification(drop, destination, ["/repo"]);
    await ingestDropClassification(drop, destination, ["/repo"]);

    const staged = pendingAttachmentsForSession(destination.sessionId);
    expect(staged).toHaveLength(2);
    expect(staged.map((a) => a.kind)).toEqual(["document", "path-file"]);
  });

  it("admits distinct same-named paths and preserves line-range identity", async () => {
    const result = await stageComposerMutation(destination, [
      {
        id: "root-a",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootA",
        path: "deck.pptx",
        name: "deck.pptx",
      },
      {
        id: "root-b",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootB",
        path: "deck.pptx",
        name: "deck.pptx",
      },
      {
        id: "dir-1",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootA",
        path: "dir1/deck.pptx",
        name: "deck.pptx",
      },
      {
        id: "dir-2",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootA",
        path: "dir2/deck.pptx",
        name: "deck.pptx",
      },
      {
        id: "ext-1",
        kind: "external-file",
        projectId: "project-1",
        path: "/ext1/deck.pptx",
        name: "deck.pptx",
      },
      {
        id: "ext-2",
        kind: "external-file",
        projectId: "project-1",
        path: "/ext2/deck.pptx",
        name: "deck.pptx",
      },
      {
        id: "whole",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootA",
        path: "foo.ts",
        name: "foo.ts",
      },
      {
        id: "range-1",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootA",
        path: "foo.ts",
        name: "foo.ts",
        startLine: 10,
        endLine: 20,
      },
      {
        id: "range-2",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootA",
        path: "foo.ts",
        name: "foo.ts",
        startLine: 30,
        endLine: 40,
      },
      {
        id: "range-1-dup",
        kind: "path-file",
        projectId: "project-1",
        rootId: "rootA",
        path: "foo.ts",
        name: "foo.ts",
        startLine: 10,
        endLine: 20,
      },
    ]);

    expect(result).toEqual({ ok: true });
    expect(
      pendingAttachmentsForSession(destination.sessionId).map((a) => a.id),
    ).toEqual([
      "root-a",
      "root-b",
      "dir-1",
      "dir-2",
      "ext-1",
      "ext-2",
      "whole",
      "range-1",
      "range-2",
    ]);
  });

  it("keeps restored @label/path distinct from fresh literal @-prefixed path while deduplicating ordinary repeats", async () => {
    const destination = { projectId: "project-1", sessionId: "session-wire-id" };
    const restoredSecondary = {
      id: "restored-secondary",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "rootB",
      path: "@assets/notes.txt",
      name: "notes.txt",
      preserveWirePath: true,
    };
    const freshLiteral = {
      id: "fresh-literal",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "rootB",
      path: "@assets/notes.txt",
      name: "notes.txt",
    };
    const freshLiteralRepeat = {
      id: "fresh-literal-dup",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "rootB",
      path: "@assets/notes.txt",
      name: "notes.txt",
    };
    const restoredLiteralEscaped = {
      id: "restored-literal-escaped",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "rootB",
      path: "./@assets/notes.txt",
      name: "notes.txt",
      preserveWirePath: true,
    };

    const result = await stageComposerMutation(destination, [
      restoredSecondary as never,
      freshLiteral,
      freshLiteralRepeat,
      restoredLiteralEscaped as never,
    ]);
    expect(result).toEqual({ ok: true });
    expect(
      pendingAttachmentsForSession(destination.sessionId).map((a) => a.id),
    ).toEqual(["restored-secondary", "fresh-literal"]);
  });
});
