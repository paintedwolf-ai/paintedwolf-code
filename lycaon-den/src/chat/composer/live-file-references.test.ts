// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { Project } from "../../api/types.ts";
import { mockAttachmentCapabilities } from "../../api/mocks/fixtures.ts";
import { setPreflightReport } from "../../platform/persistence/preflight-report.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { ingestDropClassification, addToChat, addSelectedTextToChat, registerComposerAttachmentSink, resetComposerAttachmentSinkForTests } from "./add-to-chat.ts";
import { pendingAttachmentsForSession, resetComposerAttachmentsForTests, addPendingAttachments } from "./composer-attachment-store.ts";
import { resetComposerDocumentStoreForTests } from "./composer-document-store.ts";
import { promptPartsFromPendingAttachments } from "./prompt-parts.ts";
import { retainedComposerAttachment } from "./composer-attachment-persistence.ts";
import { attachmentChipDetail, attachmentPreviewSnippet, countsAsImage, revokeComposerAttachment } from "./composer-attachments.ts";
import { restorePendingAttachments } from "../transcript/content/restore-attachments.ts";
import { projectUserMessageParts, transcriptChipTarget } from "../transcript/content/user-message-parts.ts";

vi.mock("../../platform/files/read-path-bytes.ts", () => ({ readPathBytes: vi.fn(), importPathKind: vi.fn() }));
import { readPathBytes } from "../../platform/files/read-path-bytes.ts";

const upload = vi.fn();
const destination = { projectId: "project", sessionId: "chat" };
const file = { id: "file", kind: "external-file" as const, name: "notes.txt", projectId: "project", path: "/outside/notes.txt", startLine: 3, endLine: 5 };

beforeEach(() => {
  resetAppStateSnapshotForTests();
  resetComposerAttachmentsForTests();
  resetComposerAttachmentSinkForTests();
  resetComposerDocumentStoreForTests();
  upload.mockReset();
  vi.mocked(readPathBytes).mockReset();
  setLycaonClientForTest(stubClient({ uploadAttachment: upload }));
  setPreflightReport({ overall: "ok", probes: [], attachment_capabilities: mockAttachmentCapabilities });
});

describe("live file references", () => {
  it("keeps a bounded thumbnail and source coordinates for an in-project image", async () => {
    const createObjectURL = vi.fn(() => "blob:thumbnail");
    vi.stubGlobal("URL", { createObjectURL, revokeObjectURL: vi.fn() });
    vi.mocked(readPathBytes).mockResolvedValue(new Uint8Array([1, 2, 3]));
    try {
      await ingestDropClassification({ kind: "path-file", projectId: "project", rootId: "root", path: "assets/shot.png", absolutePath: "/project/assets/shot.png" }, destination, ["/project"]);
      expect(readPathBytes).toHaveBeenCalledWith("/project/assets/shot.png", "project", mockAttachmentCapabilities.max_image_bytes);
      expect(pendingAttachmentsForSession("chat")).toMatchObject([{ kind: "path-file", path: "assets/shot.png", rootId: "root", previewUrl: "blob:thumbnail", mediaType: "image/png" }]);
      expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat")).attachments).toEqual([]);
    } finally { vi.unstubAllGlobals(); }
  });

  it("keeps an image reference even when its optional local preview fails", async () => {
    vi.mocked(readPathBytes).mockRejectedValue(new Error("preview unavailable"));
    await ingestDropClassification({ kind: "path-file", projectId: "project", rootId: "root", path: "shot.png", absolutePath: "/project/shot.png" }, destination, ["/project"]);
    expect(pendingAttachmentsForSession("chat")).toMatchObject([{ kind: "path-file", path: "shot.png", mediaType: "image/png" }]);
  });

  it("retains a native document projection alongside its project-root address", async () => {
    vi.mocked(readPathBytes).mockResolvedValue(new Uint8Array([1, 2, 3]));
    upload.mockResolvedValue({ blob_id: "document-blob", filename: "report.pdf", kind: "document", mime: "application/pdf", bytes: 3 });
    const classification = { kind: "projected-file" as const, projectId: "project", rootId: "root", path: "docs/report.pdf", absolutePath: "/project/docs/report.pdf" };
    await ingestDropClassification(classification, destination, ["/project"]);
    expect(pendingAttachmentsForSession("chat")).toMatchObject([{ kind: "document", blobId: "document-blob" }, { kind: "path-file", path: "docs/report.pdf", rootId: "root" }]);
  });

  it("trusts the detected upload family when a document suffix contains an image", async () => {
    vi.mocked(readPathBytes).mockResolvedValue(new Uint8Array([1, 2, 3]));
    upload.mockResolvedValue({ blob_id: "image-blob", filename: "report.pdf", kind: "image", mime: "image/png", bytes: 3 });
    await ingestDropClassification({ kind: "projected-file", projectId: "project", rootId: "root", path: "report.pdf", absolutePath: "/project/report.pdf" }, destination, ["/project"]);
    expect(pendingAttachmentsForSession("chat")).toMatchObject([{ kind: "path-file", path: "report.pdf", mediaType: "image/png" }]);
    expect(pendingAttachmentsForSession("chat")).toHaveLength(1);
  });

  it("keeps a native projection read failure visible as a rejected chip", async () => {
    vi.mocked(readPathBytes).mockRejectedValue({ code: "attachment_too_large" });
    await ingestDropClassification({ kind: "projected-file", projectId: "project", rootId: "root", path: "report.pdf", absolutePath: "/project/report.pdf" }, destination, ["/project"]);
    expect(pendingAttachmentsForSession("chat")).toMatchObject([{ kind: "reject", rejectMessage: "Attachment is too large for one message" }]);
  });

  it("keeps disk files and folders through staging, persistence, and wire projection", async () => {
    await ingestDropClassification({ kind: "external-file", absolutePath: file.path }, destination, []);
    await ingestDropClassification({ kind: "external-folder", absolutePath: "/outside/folder" }, destination, []);
    const pending = pendingAttachmentsForSession("chat");
    expect(pending.map(attachmentChipDetail)).toEqual([file.path, "/outside/folder"]);
    expect(upload).not.toHaveBeenCalled();
    const retained = pending.map(a => retainedComposerAttachment({ ...a, previewUrl: "blob:temporary" }, "project")!);
    expect(JSON.stringify(retained)).not.toContain("blob:temporary");
    expect(promptPartsFromPendingAttachments(retained)).toEqual({ attachments: [], secrets: [], references: [
      { kind: "external-file", project_id: "project", path: file.path },
      { kind: "external-folder", project_id: "project", path: "/outside/folder" },
    ] });
  });

  it("deduplicates external selections by exact project, path, and range", async () => {
    await addToChat(file, { destination });
    await addToChat({ ...file, name: "same notes" }, { destination });
    await addToChat({ ...file, startLine: 7, endLine: 9 }, { destination });
    expect(pendingAttachmentsForSession("chat")).toHaveLength(2);
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat")).references[0]).toEqual({
      kind: "external-file", project_id: "project", path: file.path, start_line: 3, end_line: 5,
    });
    expect(attachmentPreviewSnippet(file)).toBe("/outside/notes.txt:3–5");
    await expect(addToChat(file, { destination: { projectId: "other", sessionId: "other" } })).resolves.toMatchObject({ ok: false });
  });

  it("validates external persisted identity and retains image presentation hints", () => {
    const image = { ...file, path: "/outside/shot.png", mediaType: "image/png" };
    expect(countsAsImage(image)).toBe(true);
    expect(retainedComposerAttachment(image, "project")).toMatchObject({ kind: "external-file", mediaType: "image/png" });
    for (const invalid of [{ ...file, path: "relative.txt" }, { ...file, projectId: "other" }, { ...file, startLine: 0 }, { ...file, endLine: 1 }]) {
      expect(retainedComposerAttachment(invalid, "project")).toBeUndefined();
    }
    expect(retainedComposerAttachment({ ...file, path: "C:\\Users\\person\\notes.txt" }, "project")).toBeDefined();
  });

  it("enforces the reference count and shared image allowance", () => {
    setPreflightReport({ overall: "ok", probes: [], attachment_capabilities: { ...mockAttachmentCapabilities, max_references: 1, max_images: 1 } });
    expect(addPendingAttachments("chat", [{ ...file, mediaType: "image/png" }]).ok).toBe(true);
    expect(addPendingAttachments("chat", [{ ...file, id: "second", path: "/outside/other.txt" }]).ok).toBe(false);
    expect(addPendingAttachments("chat", [{ id: "upload", kind: "image", name: "shot", mime: "image/png", blobId: "blob", byteLength: 1 }]).ok).toBe(false);
  });

  it("restores the original image source without relinking its derived artifact twice", () => {
    const parts = [{ content: "source", origin: "retrieval" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      reference_kind: "external_file" as const, path: "/outside/shot.png", media_type: "image/png", artifact_id: "derived" }];
    const projected = projectUserMessageParts("", parts);
    expect(projected.chips[0]).toMatchObject({ kind: "external-file", detail: "/outside/shot.png" });
    expect(transcriptChipTarget(projected.chips[0]!)).toBeNull();
    const pending = restorePendingAttachments({ ...destination, project: undefined, contentParts: parts, artifactIds: ["derived", "independent"] }).pending;
    expect(pending).toMatchObject([{ kind: "artifact", artifactId: "independent" }, { kind: "external-file", path: "/outside/shot.png", mediaType: "image/png" }]);
    expect(promptPartsFromPendingAttachments(pending).references).toEqual([
      { kind: "artifact", project_id: "project", artifact_id: "independent" },
      { kind: "external-file", project_id: "project", path: "/outside/shot.png" },
    ]);
  });

  it("restores uploaded image blobs once, preserving an unrelated artifact", () => {
    const parts = [{ content: "upload", origin: "attachment" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      source: "shot.png", media_type: "image/png", attachment_kind: "image" as const, blob_id: "a".repeat(64), size_bytes: 10, artifact_id: "upload-derived" }];
    const pending = restorePendingAttachments({ ...destination, project: undefined, contentParts: parts, artifactIds: ["upload-derived", "independent"] }).pending;
    expect(pending).toMatchObject([{ kind: "artifact", artifactId: "independent" }, { kind: "image", blobId: "a".repeat(64) }]);
  });

  it("restores an external folder without requiring a project root", () => {
    const parts = [{ content: "folder", origin: "retrieval" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      reference_kind: "external_folder" as const, path: "/outside/folder" }];
    expect(restorePendingAttachments({ ...destination, project: undefined, contentParts: parts }).pending).toMatchObject([{ kind: "external-folder", path: "/outside/folder" }]);
  });

  it("releases locally measured path image previews", () => {
    const revoke = vi.fn();
    vi.stubGlobal("URL", { revokeObjectURL: revoke });
    try { revokeComposerAttachment({ ...file, previewUrl: "blob:preview" }); expect(revoke).toHaveBeenCalledWith("blob:preview"); }
    finally { vi.unstubAllGlobals(); }
  });

  it("uses one project-scoped whole-file intake for PPTX actions and drops, and deduplicates retries", async () => {
    const pptxBytes = new TextEncoder().encode("PK\x03\x04slide-2-unique-marker");
    vi.mocked(readPathBytes).mockResolvedValue(pptxBytes);
    upload.mockResolvedValue({
      blob_id: "c".repeat(64),
      filename: "deck.pptx",
      kind: "document",
      mime: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
      bytes: pptxBytes.byteLength,
    });
    const roots = [{ id: "root-a", path: "/repo-a" }];

    // Files-tree / whole-file addToChat
    const actionResult = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "slides/deck.pptx", name: "deck.pptx" },
      { destination, roots },
    );
    expect(actionResult).toEqual({ ok: true, destination });
    const fromAction = promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat"));
    expect(fromAction).toEqual({
      attachments: [{ blob_id: "c".repeat(64) }],
      references: [{ kind: "path-file", project_id: "project", root_id: "root-a", path: "slides/deck.pptx" }],
      secrets: [],
    });

    // Retry via native drop does not duplicate either half of the document/reference pair
    const retryDrop = await ingestDropClassification(
      { kind: "projected-file", projectId: "project", rootId: "root-a", path: "slides/deck.pptx", absolutePath: "/repo-a/slides/deck.pptx" },
      destination,
      ["/repo-a"],
    );
    expect(retryDrop).toEqual({ ok: true });
    expect(pendingAttachmentsForSession("chat")).toHaveLength(2);
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat"))).toEqual(fromAction);

    // Fresh native drop in a separate chat produces the exact same wire parts
    const dropDestination = { projectId: "project", sessionId: "chat-drop" };
    const freshDrop = await ingestDropClassification(
      { kind: "projected-file", projectId: "project", rootId: "root-a", path: "slides/deck.pptx", absolutePath: "/repo-a/slides/deck.pptx" },
      dropDestination,
      ["/repo-a"],
    );
    expect(freshDrop).toEqual({ ok: true });
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat-drop"))).toEqual(fromAction);
  });

  it("keeps renamed non-documents as plain path-file references and preserves ranged text without uploading", async () => {
    vi.mocked(readPathBytes).mockResolvedValue(new TextEncoder().encode("plain notes"));
    upload.mockResolvedValue({
      blob_id: "d".repeat(64),
      filename: "notes.pptx",
      kind: "text",
      mime: "text/plain",
      bytes: 11,
    });
    const roots = [{ id: "root-a", path: "/repo-a" }];

    const renamed = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "docs/notes.pptx", name: "notes.pptx" },
      { destination, roots },
    );
    expect(renamed).toEqual({ ok: true, destination });
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat"))).toEqual({
      attachments: [],
      references: [{ kind: "path-file", project_id: "project", root_id: "root-a", path: "docs/notes.pptx" }],
      secrets: [],
    });

    upload.mockClear();
    vi.mocked(readPathBytes).mockClear();
    const ranged = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "docs/notes.pptx", name: "notes.pptx", startLine: 4, endLine: 9 },
      { destination, roots },
    );
    expect(ranged).toEqual({ ok: true, destination });
    expect(readPathBytes).not.toHaveBeenCalled();
    expect(upload).not.toHaveBeenCalled();
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat")).references).toEqual([
      { kind: "path-file", project_id: "project", root_id: "root-a", path: "docs/notes.pptx" },
      { kind: "path-file", project_id: "project", root_id: "root-a", path: "docs/notes.pptx", start_line: 4, end_line: 9 },
    ]);
  });

  it("preserves distinct provenance for a same-named document in a different root", async () => {
    const roots = [
      { id: "root-a", path: "/repo-a" },
      { id: "root-b", path: "/repo-b" },
    ];
    const bytesA = new TextEncoder().encode("PK\x03\x04root-a-deck");
    const bytesB = new TextEncoder().encode("PK\x03\x04root-b-deck");
    vi.mocked(readPathBytes)
      .mockResolvedValueOnce(bytesA)
      .mockResolvedValueOnce(bytesB);
    upload
      .mockResolvedValueOnce({
        blob_id: "1".repeat(64),
        filename: "deck.pptx",
        kind: "document",
        mime: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
        bytes: 15,
      })
      .mockResolvedValueOnce({
        blob_id: "2".repeat(64),
        filename: "deck.pptx",
        kind: "document",
        mime: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
        bytes: 15,
      });

    await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "slides/deck.pptx", name: "deck.pptx" },
      { destination, roots },
    );
    await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-b", path: "slides/deck.pptx", name: "deck.pptx" },
      { destination, roots },
    );

    expect(readPathBytes).toHaveBeenNthCalledWith(1, "/repo-a/slides/deck.pptx", "project", mockAttachmentCapabilities.max_upload_bytes);
    expect(readPathBytes).toHaveBeenNthCalledWith(2, "/repo-b/slides/deck.pptx", "project", mockAttachmentCapabilities.max_upload_bytes);
    expect(upload).toHaveBeenCalledTimes(2);
    const uploadedBytes = async (callIndex: number): Promise<Uint8Array> => {
      const body = upload.mock.calls[callIndex]![3];
      return body instanceof Uint8Array ? body : new Uint8Array(await (body as Blob).arrayBuffer());
    };
    expect(Array.from(await uploadedBytes(0))).toEqual(Array.from(bytesA));
    expect(Array.from(await uploadedBytes(1))).toEqual(Array.from(bytesB));
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat"))).toEqual({
      attachments: [{ blob_id: "1".repeat(64) }, { blob_id: "2".repeat(64) }],
      references: [
        { kind: "path-file", project_id: "project", root_id: "root-a", path: "slides/deck.pptx" },
        { kind: "path-file", project_id: "project", root_id: "root-b", path: "slides/deck.pptx" },
      ],
      secrets: [],
    });
  });

  it("fails atomically without staging partial chips when a repo document import is rejected", async () => {
    vi.mocked(readPathBytes).mockRejectedValue({ code: "attachment_too_large" });
    const result = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "slides/huge.pptx", name: "huge.pptx" },
      { destination, roots: [{ id: "root-a", path: "/repo-a" }] },
    );
    expect(result).toEqual({ ok: false, reason: "Attachment is too large for one message" });
    expect(pendingAttachmentsForSession("chat")).toEqual([]);
  });

  it("refuses cross-project repo documents before reading bytes or uploading", async () => {
    const result = await addToChat(
      { kind: "path-file", projectId: "project-a", rootId: "root-a", path: "slides/deck.pptx", name: "deck.pptx" },
      { destination: { projectId: "project-b", sessionId: "chat-b" }, roots: [{ id: "root-a", path: "/repo-a" }] },
    );
    expect(result).toEqual({ ok: false, reason: "Choose a chat in the same project as this reference." });
    expect(readPathBytes).not.toHaveBeenCalled();
    expect(upload).not.toHaveBeenCalled();
    expect(pendingAttachmentsForSession("chat-b")).toEqual([]);
  });

  it("resolves literal @directories against the selected root, preserves selected rootId in nested roots, and blocks traversal", async () => {
    registerComposerAttachmentSink({
      sessionId: () => "other-chat",
      blockReason: () => null,
      projectId: () => "other-project",
      projectRoots: () => [{ id: "root-a", path: "/foreign-repo" }],
      reveal: () => {},
    });
    // Without explicit roots, a sink belonging to another project must not supply roots.
    const foreignSinkResult = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "slides/deck.pptx", name: "deck.pptx" },
      { destination },
    );
    expect(foreignSinkResult).toEqual({ ok: false, reason: "Attachment storage is unavailable — try again" });
    expect(readPathBytes).not.toHaveBeenCalled();
    expect(upload).not.toHaveBeenCalled();

    // Colliding-label case: root A has literal "@assets/deck.pptx" while root B is labeled "assets".
    const collidingRoots = [
      { id: "root-a", label: "main", path: "/repo-a" },
      { id: "root-b", label: "assets", path: "/repo-b" },
    ];
    const bytesA = new TextEncoder().encode("PK\x03\x04root-a-literal-at-assets");
    const bytesNotes = new TextEncoder().encode("PK\x03\x04root-a-literal-at-notes");
    vi.mocked(readPathBytes).mockImplementation(async (absPath) => {
      if (absPath === "/repo-a/@assets/deck.pptx") return bytesA;
      if (absPath === "/repo-a/@notes/deck.pptx") return bytesNotes;
      throw new Error(`unexpected path: ${absPath}`);
    });
    upload.mockImplementation(async (_projectId, filename, _mime, file: File) => {
      const text = await file.text();
      return {
        blob_id: text.includes("at-assets") ? "a".repeat(64) : "b".repeat(64),
        filename,
        kind: "document",
        mime: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
        bytes: file.size,
      };
    });

    const colliding = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "@assets/deck.pptx", name: "deck.pptx" },
      { destination, roots: collidingRoots },
    );
    expect(colliding).toEqual({ ok: true, destination });
    expect(readPathBytes).toHaveBeenCalledWith("/repo-a/@assets/deck.pptx", "project", mockAttachmentCapabilities.max_upload_bytes);

    // Literal @directory without any matching root label.
    const unlabeledAtDir = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "@notes/deck.pptx", name: "deck.pptx" },
      { destination, roots: collidingRoots },
    );
    expect(unlabeledAtDir).toEqual({ ok: true, destination });
    expect(readPathBytes).toHaveBeenCalledWith("/repo-a/@notes/deck.pptx", "project", mockAttachmentCapabilities.max_upload_bytes);

    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat"))).toEqual({
      attachments: [{ blob_id: "a".repeat(64) }, { blob_id: "b".repeat(64) }],
      references: [
        { kind: "path-file", project_id: "project", root_id: "root-a", path: "./@assets/deck.pptx" },
        { kind: "path-file", project_id: "project", root_id: "root-a", path: "./@notes/deck.pptx" },
      ],
      secrets: [],
    });

    // Nested roots: keep the selected rootId and literal path without silently switching roots.
    const nestedDest = { projectId: "project", sessionId: "chat-nested" };
    const nestedRoots = [
      { id: "root-parent", path: "/repo" },
      { id: "root-nested", path: "/repo/packages/sub" },
    ];
    vi.mocked(readPathBytes).mockResolvedValueOnce(new TextEncoder().encode("PK\x03\x04nested-deck"));
    upload.mockResolvedValueOnce({
      blob_id: "f".repeat(64),
      filename: "deck.pptx",
      kind: "document",
      mime: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
      bytes: 15,
    });
    const nestedResult = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-parent", path: "packages/sub/slides/deck.pptx", name: "deck.pptx" },
      { destination: nestedDest, roots: nestedRoots },
    );
    expect(nestedResult).toEqual({ ok: true, destination: nestedDest });
    expect(readPathBytes).toHaveBeenCalledWith(
      "/repo/packages/sub/slides/deck.pptx",
      "project",
      mockAttachmentCapabilities.max_upload_bytes,
    );
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat-nested"))).toEqual({
      attachments: [{ blob_id: "f".repeat(64) }],
      references: [{ kind: "path-file", project_id: "project", root_id: "root-parent", path: "packages/sub/slides/deck.pptx" }],
      secrets: [],
    });

    // Containment check: traversal escaping the selected root is rejected with zero reads or uploads.
    vi.mocked(readPathBytes).mockClear();
    upload.mockClear();
    const escapeResult = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "../escape.pptx", name: "escape.pptx" },
      { destination: { projectId: "project", sessionId: "chat-escape" }, roots: collidingRoots },
    );
    expect(escapeResult).toEqual({ ok: false, reason: "Attachment storage is unavailable — try again" });
    expect(readPathBytes).not.toHaveBeenCalled();
    expect(upload).not.toHaveBeenCalled();
    expect(pendingAttachmentsForSession("chat-escape")).toEqual([]);
  });

  it("preserves released-format and new-format transcript locators across restore, persistence, and re-send", () => {
    const project = {
      id: "project",
      name: "Project",
      roots: [
        { id: "root-a", label: "main", path: "/repo-a", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
        { id: "root-b", label: "assets", path: "/repo-b", is_primary: false, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
      ],
    } as unknown as Project;
    const parts = [
      // Released-format historic secondary-root B/notes.txt: MUST stay "@assets/notes.txt" (no "./" prepended).
      {
        content: "B/notes.txt",
        origin: "retrieval" as const,
        authority: "none" as const,
        trust_tier: "untrusted" as const,
        reference_kind: "path_file" as const,
        root_id: "root-b",
        path: "@assets/notes.txt",
      },
      // New-format secondary-root B/@assets/notes.txt: stays "@assets/@assets/notes.txt".
      {
        content: "B/@assets/notes.txt",
        origin: "retrieval" as const,
        authority: "none" as const,
        trust_tier: "untrusted" as const,
        reference_kind: "path_file" as const,
        root_id: "root-b",
        path: "@assets/@assets/notes.txt",
      },
      // New-format active-root A/@assets/notes.txt: stays "./@assets/notes.txt".
      {
        content: "A/@assets/notes.txt",
        origin: "retrieval" as const,
        authority: "none" as const,
        trust_tier: "untrusted" as const,
        reference_kind: "path_file" as const,
        root_id: "root-a",
        path: "./@assets/notes.txt",
      },
    ];
    const restored = restorePendingAttachments({ ...destination, project, contentParts: parts }).pending;
    const persisted = restored.map((a) => retainedComposerAttachment(a, "project")!);
    expect(promptPartsFromPendingAttachments(persisted).references).toEqual([
      { kind: "path-file", project_id: "project", root_id: "root-b", path: "@assets/notes.txt" },
      { kind: "path-file", project_id: "project", root_id: "root-b", path: "@assets/@assets/notes.txt" },
      { kind: "path-file", project_id: "project", root_id: "root-a", path: "./@assets/notes.txt" },
    ]);
  });

  it("adds a file whose name holds a backslash under its own name", async () => {
    vi.mocked(readPathBytes).mockResolvedValue(new TextEncoder().encode("%PDF-1.4\n"));
    upload.mockImplementation(async (_projectId, filename, _mime, body: File) => ({
      blob_id: "a".repeat(64), filename, kind: "document", mime: "application/pdf", bytes: body.size,
    }));
    const added = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "docs/a\\b.pdf", name: "" },
      { destination, roots: [{ id: "root-a", path: "/repo" }] },
    );
    expect(added).toEqual({ ok: true, destination });
    expect(readPathBytes).toHaveBeenCalledWith("/repo/docs/a\\b.pdf", "project", mockAttachmentCapabilities.max_upload_bytes);
    const staged = pendingAttachmentsForSession("chat");
    expect(staged.find((item) => item.kind === "path-file")).toMatchObject({ path: "docs/a\\b.pdf", name: "a\\b.pdf" });
    expect(promptPartsFromPendingAttachments(staged).references).toEqual([
      { kind: "path-file", project_id: "project", root_id: "root-a", path: "docs/a\\b.pdf" },
    ]);
  });

  it("sends the exact bytes and reference path of brief.pdf with trailing space instead of sibling brief.pdf", async () => {
    const trimmedBytes = new TextEncoder().encode("%PDF-1.4\nTRIMMED-SIBLING-BYTES\n");
    const trailingBytes = new TextEncoder().encode("%PDF-1.4\nTRAILING-SPACE-BYTES\n");
    const disk = new Map<string, Uint8Array>([
      ["/repo/brief.pdf", trimmedBytes],
      ["/repo/brief.pdf ", trailingBytes],
    ]);
    vi.mocked(readPathBytes).mockImplementation(async (absPath) => {
      const data = disk.get(absPath);
      if (!data) throw new Error(`missing file: ${JSON.stringify(absPath)}`);
      return data;
    });

    const uploadedByBlobId = new Map<string, { filename: string; body: string }>();
    let blobSeq = 0;
    upload.mockImplementation(async (_projectId, filename, _mime, file: File) => {
      const body = new TextDecoder().decode(new Uint8Array(await file.arrayBuffer()));
      const blobId = String(++blobSeq).repeat(64);
      uploadedByBlobId.set(blobId, { filename, body });
      return {
        blob_id: blobId,
        filename,
        kind: "document",
        mime: "application/pdf",
        bytes: file.size,
      };
    });

    const roots = [{ id: "root-a", path: "/repo" }];
    const added = await addToChat(
      { kind: "path-file", projectId: "project", rootId: "root-a", path: "brief.pdf ", name: "brief.pdf " },
      { destination, roots },
    );
    expect(added).toEqual({ ok: true, destination });
    expect(readPathBytes).toHaveBeenCalledWith(
      "/repo/brief.pdf ",
      "project",
      mockAttachmentCapabilities.max_upload_bytes,
    );

    const staged = pendingAttachmentsForSession("chat");
    const pathChip = staged.find((item) => item.kind === "path-file");
    expect(pathChip).toMatchObject({ kind: "path-file", path: "brief.pdf ", name: "brief.pdf " });

    const wire = promptPartsFromPendingAttachments(staged);
    expect(wire.references).toEqual([
      { kind: "path-file", project_id: "project", root_id: "root-a", path: "brief.pdf " },
    ]);
    expect(wire.attachments).toHaveLength(1);
    const serverPayload = uploadedByBlobId.get(wire.attachments[0]!.blob_id);
    expect(serverPayload?.body).toBe("%PDF-1.4\nTRAILING-SPACE-BYTES\n");

    // Native drop of the same trailing-space file also preserves exact bytes and path.
    const dropDestination = { projectId: "project", sessionId: "chat-drop-space" };
    const dropped = await ingestDropClassification(
      { kind: "projected-file", projectId: "project", rootId: "root-a", path: "brief.pdf ", absolutePath: "/repo/brief.pdf " },
      dropDestination,
      ["/repo"],
    );
    expect(dropped).toEqual({ ok: true });
    const dropWire = promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat-drop-space"));
    expect(dropWire.references).toEqual([
      { kind: "path-file", project_id: "project", root_id: "root-a", path: "brief.pdf " },
    ]);
    expect(dropWire.attachments).toHaveLength(1);
    expect(uploadedByBlobId.get(dropWire.attachments[0]!.blob_id)?.body).toBe("%PDF-1.4\nTRAILING-SPACE-BYTES\n");

    // Selected text from a trailing-space file preserves its exact path reference.
    const selDestination = { projectId: "project", sessionId: "chat-sel-space" };
    const selResult = await addSelectedTextToChat(
      "important clause",
      null,
      { projectId: "project", rootId: "root-a", path: "brief.pdf ", text: "important clause" },
      { destination: selDestination },
    );
    expect(selResult).toEqual({ ok: true, destination: selDestination });
    expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat-sel-space")).references).toEqual([
      { kind: "path-file", project_id: "project", root_id: "root-a", path: "brief.pdf " },
    ]);
  });
});
