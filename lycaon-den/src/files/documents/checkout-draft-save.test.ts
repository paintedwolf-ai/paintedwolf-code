// @vitest-environment jsdom
import "../../test/document-outbox-fixture.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createRoot } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  configureEditorDocuments, presentOpenedDocument, receiveOpenedEditorDocument, resetEditorDocumentsForTests,
} from "./editor-document.ts";
import { mergeApplyPayload } from "./buffer-merge.ts";
import { createFileDocumentCommands } from "./file-document-commands.ts";
import { createFileMergeCommands } from "./file-merge-commands.ts";
import { filesBufferText, projectFilesState } from "./files-buffer-state.ts";
import { applyFilesBufferEditorDocument, applyFilesBufferLoad } from "./project-files-buffer-io.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "./project-files-buffer-lifecycle.ts";
import { openFileBufferSource } from "../source/files-source-read.ts";

const projectId = "p1";
const removed = "22222222-2222-4222-8222-222222222222";
const live = "11111111-1111-4111-8111-111111111111";
const EMPTY = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
const draft = "one\ndraft\n";

/** One file in the live checkout, which refuses a write that names another version, as the host does. */
class Checkout {
  /** Every text a write replaced. */
  readonly replaced: string[] = [];
  /** Runs before the next write is judged. */
  before: (() => void) | undefined;
  beforeCreate: (() => void) | undefined;
  constructor(public file: { text: string; sha: string } | null) {}
  private writes = 0;

  read = vi.fn(async () => {
    if (!this.file) throw new LycaonApiError("not found", 404, "source_not_found");
    return {
      file_id: "", version_id: "", workspace_id: "ws", workspace_kind: "project" as const, root_id: "r1", path: "a.txt",
      content: this.file.text, sha256: this.file.sha, encoding: "utf-8" as const, writable: true, over_limit: false,
      binary: false, size_bytes: this.file.text.length,
    };
  });
  create = vi.fn(async () => {
    this.beforeCreate?.();
    if (this.file) throw new LycaonApiError("exists", 409, "source_already_exists");
    this.file = { text: "", sha: EMPTY };
    return { root_id: "r1", path: "a.txt", kind: "file" as const };
  });
  replace = vi.fn(async (_project: string, request: { content: string; base_sha256: string }) => {
    this.before?.();
    this.before = undefined;
    if (!this.file) throw new LycaonApiError("not found", 404, "source_not_found");
    if (request.base_sha256 !== this.file.sha) throw new LycaonApiError("changed", 409, "source_write_conflict");
    this.replaced.push(this.file.text);
    this.file = { text: request.content, sha: `written-${++this.writes}` };
    return { path: "a.txt", size_bytes: request.content.length, sha256: this.file.sha };
  });
}

async function unavailableDraft(checkout: Checkout, eol: "lf" | "crlf" = "lf") {
  const host = new DocumentFixture(draft, {
    id: "doc-1", project_id: projectId, root_id: "r1", branch_id: `worktree:${removed}`, base_content: "one\n", base_sha256: "base",
    dirty: true, absent: true, checkout_unavailable: true, eol, base_eol: eol,
  });
  const client = stubClient({
    openEditorDocument: vi.fn(async () => host.snapshot()),
    syncEditorDocument: host.sync,
    submitEditorDocumentUpdate: host.submit,
    publishEditorDocumentPresence: vi.fn(async () => undefined),
    getProjectSource: checkout.read,
    createProjectSourceEntry: checkout.create,
    replaceProjectSource: checkout.replace,
  });
  disconnect = configureEditorDocuments(projectId, () => client, () => undefined, {
    get: (key) => projectFilesState(projectId).byKey[key],
    all: () => Object.values(projectFilesState(projectId).byKey),
  }, () => "ws");
  let key = openFilesBuffer(projectId, { rootId: "r1", rootLabel: "repo", path: "a.txt", documentId: "doc-1", intent: "permanent" });
  const opened = await openFileBufferSource(client, projectId, projectFilesState(projectId).byKey[key]!);
  const presented = presentOpenedDocument(opened.document, opened.retained);
  const adopted = await receiveOpenedEditorDocument(projectId, client, opened.document!, presented?.confirmed, opened.reservation);
  key = applyFilesBufferLoad(projectId, key, opened.source, presented?.loaded);
  applyFilesBufferEditorDocument(projectId, key, adopted!);
  opened.reservation?.release();
  const errors: (string | null)[] = [];
  const scope = {
    projectId: () => projectId, client: () => client, sourceSessionId: () => undefined,
    state: () => projectFilesState(projectId), versionForBuffer: () => null,
    refreshScopeMarks: async () => undefined, setSaveError: (message: string | null) => { errors.push(message); },
  };
  return createRoot((dispose) => {
    disposers.push(dispose);
    const merge = createFileMergeCommands(scope);
    const documents = createFileDocumentCommands({ ...scope, openMerge: merge.openMergeForBuffer });
    return { key, host, merge, errors, save: () => documents.saveToActiveCheckout(key, { worktreeId: live }) };
  });
}

let disconnect: (() => void) | undefined;
const disposers: (() => void)[] = [];

describe("saving an unavailable checkout's draft into a live one", () => {
  beforeEach(() => { resetProjectFilesForTests(); resetEditorDocumentsForTests(); });
  afterEach(() => {
    disconnect?.();
    disconnect = undefined;
    for (const dispose of disposers.splice(0)) dispose();
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
  });

  // The file as the save finds it, before and after another writer.
  const found = {
    "the version the draft is based on": { text: "one\n", sha: "base" },
    "another version": { text: "one\nother\n", sha: "other" },
    "no file": null,
  };
  for (const [name, file] of Object.entries(found)) {
    for (const [laterName, later] of [["", undefined], ...Object.entries(found)] as const) {
      it(`replaces only a version the person has seen: ${name}${laterName && `, then ${laterName}`}`, async () => {
        const checkout = new Checkout(file && { ...file });
        const seen = new Set(["one\n", ""]);
        if (later !== undefined) checkout.before = () => { checkout.file = later && { ...later }; };
        const { key, merge, save } = await unavailableDraft(checkout);

        let saved = await save();
        const model = merge.mergeModel();
        if (model) {
          expect(saved).toBeNull();
          expect(checkout.replaced.filter((text) => !seen.has(text))).toEqual([]);
          expect(model).toMatchObject({ bufferKey: key, mine: draft, theirs: checkout.file?.text });
          expect(filesBufferText(projectFilesState(projectId).byKey[key]!)).toBe(draft);
          seen.add(model.theirs);
          await merge.applyMerge(mergeApplyPayload(model, `${model.theirs}merged\n`));
          expect(checkout.file?.text).toBe(`${model.theirs}merged\n`);
          saved = projectFilesState(projectId).activeKey;
        } else {
          expect(checkout.file?.text).toBe(draft);
        }
        expect(checkout.replaced.filter((text) => !seen.has(text))).toEqual([]);
        expect(merge.mergeModel()).toBeNull();
        expect(projectFilesState(projectId).byKey[saved!]?.worktreeId).toBe(live);
        expect(projectFilesState(projectId).byKey[key]).toBeUndefined();
      });
    }
  }

  it("reviews a merge again when the file moves before it is applied", async () => {
    const checkout = new Checkout({ text: "one\nother\n", sha: "other" });
    const { merge, save } = await unavailableDraft(checkout);
    await save();
    checkout.before = () => { checkout.file = { text: "one\nthird\n", sha: "third" }; };
    await merge.applyMerge(mergeApplyPayload(merge.mergeModel()!, "merged\n"));
    expect(checkout.replaced).toEqual([]);
    expect(merge.mergeModel()).toMatchObject({ mine: "merged\n", theirs: "one\nthird\n", theirsSha256: "third" });
  });

  it("reviews a file that appears while one is created", async () => {
    const checkout = new Checkout(null);
    checkout.beforeCreate = () => { checkout.file = { text: "one\nother\n", sha: "other" }; };
    const { merge, save } = await unavailableDraft(checkout);
    expect(await save()).toBeNull();
    expect(checkout.replaced).toEqual([]);
    expect(merge.mergeModel()).toMatchObject({ mine: draft, theirs: "one\nother\n" });
  });

  it("keeps the draft's line endings", async () => {
    const checkout = new Checkout({ text: "one\r\n", sha: "base" });
    const { save } = await unavailableDraft(checkout, "crlf");
    await save();
    expect(checkout.file?.text).toBe("one\r\ndraft\r\n");
  });
});
