// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { EditorDocument, OpenEditorDocumentRequest, ReplaceEditorDocumentRequest, SubmitEditorDocumentUpdateRequest, SyncEditorDocumentRequest } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { memoryDocumentOutbox } from "../../test/memory-document-outbox.ts";
import { clearOutsideRoot, recordOutsideRoot } from "../source/outside-namespace.ts";
import { relayDocumentOutbox, wakeEndedEdits } from "./document-outbox-relay.ts";
import { DocumentReplica } from "./document-replica.ts";

const BASE = "one\ntwo\nthree\nfour\nfive\n";
const OUTSIDE = "outside-root";
const TYPED = "one\ntwo\nthree typed\nfour\nfive\n";

function notFound(): never { throw new LycaonApiError("Missing", 404, "editor_document_not_found"); }

/** A closed tab left an unsent edit in a document that the host then ended; `successor` stands on its path. */
async function endedDocument(successor?: DocumentFixture, ends: "before the relay" | "at the delivery" = "before the relay", fields: Partial<EditorDocument> = {}) {
  const host = new DocumentFixture(BASE, fields), outbox = memoryDocumentOutbox();
  const online = stubClient({ syncEditorDocument: host.sync, submitEditorDocumentUpdate: host.submit });
  const tab = new DocumentReplica(host.snapshot(), () => online, () => {}, outbox);
  await tab.initialize();
  tab.replaceLocal(TYPED);
  await tab.close();

  const place: { successor?: DocumentFixture } = { successor };
  const requests = new Map<string, string>();
  const replace = vi.fn(async (_project: string, _id: string, request: ReplaceEditorDocumentRequest) => {
    const accepted = requests.get(request.operation_id);
    if (accepted !== undefined && accepted !== request.content) throw new LycaonApiError("Used", 409, "idempotency_conflict");
    requests.set(request.operation_id, request.content);
    return accepted === undefined ? place.successor!.replace(request.content) : place.successor!.snapshot();
  });
  const client = stubClient({
    createEditorDocumentSnapshot: async () => ends === "at the delivery" ? host.snapshot() : notFound(),
    syncEditorDocument: async (project: string, id: string, request: SyncEditorDocumentRequest) => id === host.wire.id ? host.sync(project, id, request) : place.successor!.sync(project, id, request),
    submitEditorDocumentUpdate: async (project: string, id: string, request: SubmitEditorDocumentUpdateRequest) => id === host.wire.id ? notFound() : place.successor!.submit(project, id, request),
    openEditorDocument: async (_project: string, request: OpenEditorDocumentRequest) => {
      const there = place.successor;
      if (!there || (there.wire.root_id === OUTSIDE ? request.file_id !== there.wire.file_id : request.path !== there.wire.path)) notFound();
      return there.snapshot();
    },
    replaceEditorDocument: replace,
    leaveEditorDocument: async () => undefined,
  });
  let live: DocumentReplica | undefined;
  return {
    outbox, client, place, replace, id: host.wire.id,
    relay: () => relayDocumentOutbox(host.wire.project_id, client, id => live?.accepted.id === id, outbox, () => false, undefined, {
      replica: id => live?.accepted.id === id ? live : undefined,
      at: file => live?.accepted.root_id === file.root_id && live.accepted.path === file.path ? live : undefined,
    }),
    openTab: async () => {
      live = new DocumentReplica(place.successor!.snapshot(), () => client, () => {}, outbox);
      await live.initialize();
      wakeEndedEdits(live.accepted, outbox);
      return live;
    },
  };
}

describe("unsent edits of an ended document", () => {
  afterEach(() => clearOutsideRoot("project-1"));

  it.each(["before", "after"] as const)("reach the file that replaced one outside the project, with a tab opened %s the first attempt", async (opened) => {
    recordOutsideRoot("project-1", OUTSIDE);
    const successor = new DocumentFixture(BASE, { id: "document-2", file_id: "file-2", root_id: OUTSIDE });
    const ended = await endedDocument(successor, "before the relay", { root_id: OUTSIDE });
    if (opened === "after") {
      await ended.relay();
      expect((await ended.outbox.read(ended.id)).some(record => record.kind === "update")).toBe(true);
    }
    const tab = await ended.openTab();
    await ended.relay();
    expect(successor.text.toString()).toBe(TYPED);
    expect(await ended.outbox.read(ended.id)).toEqual([]);
    await tab.close();
  });

  it.each(["before the relay", "at the delivery"] as const)("reach the document on the path where they still fit, when the document ended %s", async (ends) => {
    const successor = new DocumentFixture(`zero\n${BASE}six\n`, { id: "document-2" });
    const ended = await endedDocument(successor, ends);
    await ended.relay();
    expect(successor.text.toString()).toBe(`zero\n${TYPED}six\n`);
    expect(await ended.outbox.read(ended.id)).toEqual([]);
  });

  it("are delivered once when removing the stored records failed", async () => {
    const successor = new DocumentFixture(BASE, { id: "document-2" });
    const ended = await endedDocument(successor);
    vi.spyOn(ended.outbox, "retireUnchanged").mockRejectedValueOnce(new Error("storage is busy"));
    await ended.relay();
    expect((await ended.outbox.read(ended.id)).length).toBeGreaterThan(0);
    await relayDocumentOutbox(undefined, stubClient({ ...ended.client }), () => false, ended.outbox);
    expect(successor.text.toString()).toBe(TYPED);
    expect(ended.replace).toHaveBeenCalledTimes(1);
    expect(await ended.outbox.read(ended.id)).toEqual([]);
  });

  it.each([
    ["another text stands there", new DocumentFixture("something else\n", { id: "document-2" })],
    ["the file is an empty one", new DocumentFixture("", { id: "document-2" })],
  ])("wait and come back with undo in the next tab when %s", async (_case, successor) => {
    const text = successor.text.toString();
    const ended = await endedDocument(successor);
    await ended.relay();
    await ended.relay();
    expect(successor.text.toString()).toBe(text);
    expect((await ended.outbox.read(ended.id)).some(record => record.kind === "update")).toBe(true);

    const tab = await ended.openTab();
    await ended.relay();
    expect(tab.text.toString()).toBe(text);
    expect(await ended.outbox.read(ended.id)).toEqual([]);
    tab.stepHistory("undo");
    expect(tab.text.toString()).toBe(TYPED);
    tab.stepHistory("redo");
    expect(tab.text.toString()).toBe(text);
    await tab.close();
  });

  it("wait while the path has no file and reach the file that returns", async () => {
    const ended = await endedDocument();
    await ended.relay();
    expect((await ended.outbox.read(ended.id)).some(record => record.kind === "update")).toBe(true);
    ended.place.successor = new DocumentFixture(BASE, { id: "document-2" });
    await ended.openTab();
    await ended.relay();
    expect(ended.place.successor.text.toString()).toBe(TYPED);
    expect(await ended.outbox.read(ended.id)).toEqual([]);
  });

  it("stay stored when the path belongs to another checkout", async () => {
    const ended = await endedDocument(new DocumentFixture(BASE, { id: "document-2", branch_id: "worktree:other" }));
    await ended.relay();
    expect(ended.replace).not.toHaveBeenCalled();
    expect((await ended.outbox.read(ended.id)).some(record => record.kind === "update")).toBe(true);
  });
});
