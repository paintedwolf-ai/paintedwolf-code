// @vitest-environment jsdom
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import { LycaonApiError } from "../../api/http.ts";
import { required } from "../../test/at.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { memoryDocumentOutbox } from "../../test/memory-document-outbox.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { runEditorDocumentOperation, flushEditorDocumentDraft } from "./editor-document.ts";
import { resumeDocumentCommands } from "./document-command.ts";
import { CHECKPOINT_IDLE_MS, decodeDocumentState, DocumentReplica } from "./document-replica.ts";
import * as Y from "yjs";
import { decodeUpdate, type DocumentOutbox, type OutboxRecord } from "./document-outbox.ts";

/** The text a checkpoint's CRDT state carries; its history snapshot holds no document text. */
function checkpointText(record: OutboxRecord | undefined): string | undefined {
  if (record?.kind !== "checkpoint") return undefined;
  const doc = new Y.Doc();
  Y.applyUpdate(doc, decodeUpdate(record.state));
  const text = doc.getText("text").toString();
  doc.destroy();
  return text;
}

const identity = vi.hoisted(() => ({ value: "window" }));
vi.mock("../../platform/connection/client-identity.ts", () => ({ clientIdentity: () => identity.value, prepareClientIdentity: async () => identity.value }));
const replicas: DocumentReplica[] = [];
const views: EditorView[] = [];
afterEach(async () => {
  for (const view of views.splice(0)) { const parent = view.dom.parentElement; view.destroy(); parent?.remove(); }
  for (const replica of replicas.splice(0)) await replica.close();
  identity.value = "window";
  vi.useRealTimers();
});

async function open(fixture: DocumentFixture, outbox = memoryDocumentOutbox(), overrides = {}) {
  const client = stubClient({ syncEditorDocument: fixture.sync, submitEditorDocumentUpdate: fixture.submit,
    publishEditorDocumentPresence: vi.fn(async () => undefined), ...overrides });
  const replica = new DocumentReplica(fixture.snapshot(), () => client, () => undefined, outbox);
  replicas.push(replica);
  await replica.initialize();
  return { replica, client };
}

function viewFor(replica: DocumentReplica): EditorView {
  const parent = document.createElement("div");
  document.body.append(parent);
  const view = new EditorView({ parent, state: EditorState.create({ doc: replica.text.toString(), extensions: replica.extension }) });
  views.push(view);
  return view;
}

describe("collaborative editor documents", () => {
  it("reopens preserved history without rewriting an unchanged checkpoint", async () => {
    const fixture = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const first = await open(fixture, outbox);
    first.replica.replaceLocal("preserved edit");
    await first.replica.flush();
    const history = first.replica.history.snapshot();
    await first.replica.close();
    const commit = vi.spyOn(outbox, "commit");
    const put = vi.spyOn(outbox, "put");
    const { replica } = await open(fixture, outbox);
    expect(replica.history.snapshot()).toEqual(history);
    const view = viewFor(replica);
    replica.detachEditor(view);
    expect(replica.history.snapshot()).toEqual(history);
    await replica.preserve();
    await replica.flush();
    await replica.close();
    expect(commit).not.toHaveBeenCalled();
    expect(put).not.toHaveBeenCalled();
  });

  it("writes nothing for a synchronized document that was only opened and closed", async () => {
    const outbox = memoryDocumentOutbox();
    const commit = vi.spyOn(outbox, "commit");
    const put = vi.spyOn(outbox, "put");
    const { replica } = await open(new DocumentFixture(), outbox);
    await replica.preserve({ checkpoint: true });
    await replica.close();
    expect(commit).not.toHaveBeenCalled();
    expect(put).not.toHaveBeenCalled();
    expect(await outbox.read(replica.accepted.id)).toEqual([]);
  });

  it("hydrates offline with its host-allocated identity and synchronizes later edits", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const { replica: first, client } = await open(host, outbox);
    first.replaceLocal("saved local edit");
    await first.flush();
    const replicaId = first.doc.clientID;
    const incarnation = first.incarnation;
    await first.close();
    const checkpoint = required((await outbox.read(host.wire.id)).find(record => record.kind === "checkpoint"));
    let online = false;
    const resumed = new DocumentReplica(checkpoint.confirmed, () => online ? client : null, () => {}, outbox);
    replicas.push(resumed);
    await resumed.initialize(undefined, true);
    expect(resumed.doc.clientID).toBe(replicaId);
    expect(resumed.incarnation).toBe(incarnation);
    expect(resumed.currentText).toBe("saved local edit");
    expect(resumed.history.hasHistory).toBe(true);
    resumed.replaceLocal("typed while offline");
    await resumed.preserve();
    const pending = (await outbox.read(host.wire.id)).filter(record => record.kind === "update" && !record.acknowledged);
    expect(pending).toEqual([expect.objectContaining({ replicaId })]);
    const submit = vi.spyOn(client, "submitEditorDocumentUpdate").mockImplementation(async (project, document, request) => {
      expect(request.replica_id).toBe(replicaId);
      const update = Y.decodeUpdate(decodeUpdate(request.update));
      expect(update.structs.every(struct => struct.id.client === replicaId)).toBe(true);
      return host.submit(project, document, request);
    });
    online = true;
    await resumed.synchronize();
    await resumed.flush();
    expect(host.text.toString()).toBe("typed while offline");
    expect(submit).toHaveBeenCalled();
  });

  it.each(["unreachable", "rejected"])("handles a %s sync after the host open without losing recovery", async kind => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const { replica: first } = await open(host, outbox);
    first.replaceLocal("preserved pending edit");
    const replicaId = first.doc.clientID;
    await first.close();
    const error = kind === "unreachable" ? new BackendTransportError(new Error("Disconnected"), "unreachable")
      : new LycaonApiError("Rejected", 403, "forbidden");
    const client = stubClient({ syncEditorDocument: async () => { throw error; } });
    const resumed = new DocumentReplica(host.snapshot(), () => client, () => {}, outbox);
    replicas.push(resumed);
    if (kind === "rejected") {
      await expect(resumed.initialize()).rejects.toBe(error);
      return;
    }
    await resumed.initialize();
    expect(resumed.initialized).toBe(true);
    expect(resumed.currentText).toBe("preserved pending edit");
    expect(resumed.doc.clientID).toBe(replicaId);
    expect(resumed.pendingCount).toBeGreaterThan(0);
    resumed.replaceLocal("edited after connection loss");
    await resumed.preserve();
    expect(checkpointText((await outbox.read(host.wire.id)).find(record => record.kind === "checkpoint"))).toBe("preserved pending edit");
  });

  it("does not publish stale clean metadata when delivery finishes during suspension", async () => {
    const host = new DocumentFixture(), outbox = memoryDocumentOutbox();
    let deliver!: () => void;
    const response = new Promise<void>(resolve => { deliver = resolve; });
    const submit = vi.fn(async (...args: Parameters<DocumentFixture["submit"]>) => {
      await response;
      return host.submit(...args);
    });
    const dirty: boolean[] = [];
    const client = stubClient({ syncEditorDocument: host.sync, submitEditorDocumentUpdate: submit,
      leaveEditorDocument: async () => undefined });
    const replica = new DocumentReplica(host.snapshot(), () => client, value => dirty.push(value.dirty), outbox);
    replicas.push(replica);
    await replica.initialize();
    dirty.length = 0;
    replica.replaceLocal("unsaved work");
    const flushing = replica.flush();
    await vi.waitFor(() => expect(submit).toHaveBeenCalledOnce());
    const closing = replica.close();
    await new Promise(resolve => setTimeout(resolve, 0));
    deliver();
    await Promise.all([flushing, closing]);
    expect(dirty.length).toBeGreaterThan(0);
    expect(dirty.every(value => value)).toBe(true);
    expect(host.snapshot().dirty).toBe(true);
  });

  it("hydrates pending checkpoint text without claiming it in the confirmed vector", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const { replica: first } = await open(host, outbox);
    first.replaceLocal("pending local text");
    await first.close();
    const checkpoint = required((await outbox.read(host.wire.id)).find(record => record.kind === "checkpoint"));
    const decoded = decodeDocumentState(checkpoint.confirmed, checkpoint);
    expect(decoded.text).toBe("base");
    const replica = new DocumentReplica(checkpoint.confirmed, () => null, () => {}, outbox, undefined, undefined, decoded.confirmed);
    replicas.push(replica);
    await replica.initialize(undefined, true);
    expect(replica.currentText).toBe("pending local text");
    expect(replica.acceptedText).toBe("base");
    expect(replica.pendingCount).toBeGreaterThan(0);
  });

  it("commits undo retention with its covering checkpoint and releases it on tab close", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const { replica } = await open(host, outbox);
    replica.replaceLocal("local history");
    await replica.flush();
    await replica.preserve({ checkpoint: true });
    expect(await outbox.list(host.wire.project_id)).toEqual([expect.objectContaining({ retainedClients: ["window"] })]);
    await replica.releaseRetention();
    expect(await outbox.list(host.wire.project_id)).toEqual([expect.objectContaining({ retainedClients: [] })]);
  });

  it.each(["local", "remote", "epoch", "path"] as const)("preserves a %s change after checkpoint restoration", async (change) => {
    const fixture = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const first = await open(fixture, outbox);
    first.replica.replaceLocal("checkpointed edit");
    await first.replica.flush();
    await first.replica.close();
    if (change === "remote") fixture.replace("remote edit");
    if (change === "epoch") fixture.import("replacement epoch");
    if (change === "path") fixture.wire.path = "renamed.txt";
    const { replica } = await open(fixture, outbox);
    if (change === "local") replica.replaceLocal("local edit");
    await replica.preserve({ checkpoint: true });
    const checkpoint = (await outbox.read(fixture.wire.id)).find(record => record.kind === "checkpoint");
    if (change === "epoch") {
      // A stale epoch with nothing pending leaves the host state as the only recovery base.
      expect(checkpoint).toBeUndefined();
      return;
    }
    expect(checkpoint).toMatchObject({ path: fixture.wire.path, epoch: fixture.wire.epoch, synchronized: change !== "local" });
    expect(checkpointText(checkpoint)).toBe(replica.text.toString());
    expect(checkpoint).not.toHaveProperty("history.doc");
    if (change === "local") expect(checkpoint?.pendingOperations).toHaveLength(1);
  });

  it("recovers undo history for edits preserved after the last checkpoint", async () => {
    const fixture = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();
    const first = await open(fixture, outbox);
    first.replica.replaceLocal("first");
    await first.replica.flush();
    first.replica.history.boundary();
    first.replica.replaceLocal("second");
    await first.replica.preserve();
    expect(checkpointText((await outbox.read(fixture.wire.id)).find((record) => record.kind === "checkpoint"))).toBe("first");
    // An interruption before close reopens from the durable records alone.
    const { replica } = await open(fixture, outbox);
    expect(replica.text.toString()).toBe("second");
    replica.stepHistory("undo");
    expect(replica.text.toString()).toBe("first");
    replica.stepHistory("undo");
    expect(replica.text.toString()).toBe("base");
  });

  it("delivers a reopened window's redo even when a checkpoint preserves it before the send", async () => {
    vi.useFakeTimers();
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();
    identity.value = "left";
    const first = await open(host, outbox);
    first.replica.replaceLocal("edited");
    await first.replica.flush();
    await first.replica.close();
    const { replica: left } = await open(host, outbox);
    identity.value = "right";
    const { replica: right } = await open(host);
    left.stepHistory("undo");
    await left.flush();
    await right.synchronize();
    expect(right.text.toString()).toBe("base");
    left.stepHistory("redo");
    await left.preserve({ checkpoint: true });
    expect(left.text.toString()).toBe("edited");
    await vi.advanceTimersByTimeAsync(CHECKPOINT_IDLE_MS);
    await right.synchronize();
    expect(right.text.toString()).toBe("edited");
    expect(left.pendingCount).toBe(0);
  });

  it("acknowledges only the history a completed checkpoint covered", async () => {
    vi.useFakeTimers();
    const outbox = memoryDocumentOutbox();
    const { replica } = await open(new DocumentFixture(), outbox);
    let release = () => {};
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const commit = outbox.commit.bind(outbox);
    vi.spyOn(outbox, "commit").mockImplementationOnce(async (records, remove) => { await gate; await commit(records, remove); });
    replica.replaceLocal("first");
    const pending = replica.preserve();
    replica.history.boundary();
    replica.replaceLocal("first second");
    release();
    await pending;
    await replica.preserve({ checkpoint: true });
    const checkpoint = (await outbox.read(replica.accepted.id)).find((record) => record.kind === "checkpoint");
    expect(checkpointText(checkpoint)).toBe("first second");
  });

  it("keeps acknowledged updates until a checkpoint covers their history", async () => {
    vi.useFakeTimers();
    const fixture = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();
    const first = await open(fixture, outbox);
    first.replica.replaceLocal("first");
    await first.replica.flush();
    await vi.advanceTimersByTimeAsync(CHECKPOINT_IDLE_MS);
    first.replica.history.boundary();
    first.replica.replaceLocal("second");
    await first.replica.flush();
    // Delivered and acknowledged, but the idle checkpoint has not run: the update stays.
    expect((await outbox.read(fixture.wire.id)).map((record) => record.kind).sort()).toEqual(["checkpoint", "update"]);
    expect(checkpointText((await outbox.read(fixture.wire.id)).find((record) => record.kind === "checkpoint"))).toBe("first");
    await vi.advanceTimersByTimeAsync(CHECKPOINT_IDLE_MS);
    expect((await outbox.read(fixture.wire.id)).map((record) => record.kind)).toEqual(["checkpoint"]);
    expect(checkpointText((await outbox.read(fixture.wire.id))[0])).toBe("second");
    vi.useRealTimers();
    // An interruption between the acknowledgement and that checkpoint still recovers the undo step.
    first.replica.history.boundary();
    first.replica.replaceLocal("third");
    await first.replica.flush();
    const { replica } = await open(fixture, outbox);
    expect(replica.text.toString()).toBe("third");
    replica.stepHistory("undo");
    expect(replica.text.toString()).toBe("second");
  });

  it("captures undo history once typing pauses and appends only updates in between", async () => {
    vi.useFakeTimers();
    const outbox = memoryDocumentOutbox();
    const { replica } = await open(new DocumentFixture(), outbox);
    const commit = vi.spyOn(outbox, "commit");
    const checkpoints = () => commit.mock.calls.filter(([records]) => records.some((record) => record.kind === "checkpoint"));
    replica.replaceLocal("first");
    await replica.preserve();
    expect(commit.mock.calls[0]?.[0].map((record) => record.kind)).toEqual(["checkpoint", "update"]);
    replica.replaceLocal("first second");
    await replica.preserve();
    expect(commit.mock.calls[1]?.[0].map((record) => record.kind)).toEqual(["update"]);
    expect(checkpoints()).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(2000);
    expect(checkpoints()).toHaveLength(2);
    const latest = checkpoints()[1]?.[0].find((record) => record.kind === "checkpoint");
    expect(checkpointText(latest)).toBe("first second");
  });

  it("does no storage work when an unchanged document is preserved or flushed", async () => {
    const outbox = memoryDocumentOutbox();
    const { replica } = await open(new DocumentFixture(), outbox);
    const commit = vi.spyOn(outbox, "commit");
    const put = vi.spyOn(outbox, "put");
    viewFor(replica);
    await replica.preserve();
    await replica.preserve();
    await replica.flush();
    expect(commit).not.toHaveBeenCalled();
    expect(put).not.toHaveBeenCalled();
    replica.replaceLocal("a real edit");
    await replica.preserve();
    expect(commit).toHaveBeenCalledOnce();
    expect((await outbox.read(replica.accepted.id)).some(record => record.kind === "update")).toBe(true);
  });

  it("uses the recovered outbox snapshot without reading it twice", async () => {
    const fixture = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const read = vi.spyOn(outbox, "read");
    const client = stubClient({ syncEditorDocument: fixture.sync, submitEditorDocumentUpdate: fixture.submit });
    const recovery = await resumeDocumentCommands(client, fixture.snapshot(), outbox);
    const replica = new DocumentReplica(recovery.document, () => client, () => undefined, outbox);
    replicas.push(replica);
    await replica.initialize(recovery.records);
    expect(read).toHaveBeenCalledTimes(1);
    expect(replica.initialized).toBe(true);
    expect(replica.text.toString()).toBe(fixture.text.toString());
  });

  it("keeps the chat from authoring when delivery happens after switching chats", async () => {
    const host = new DocumentFixture();
    const submit = vi.fn(host.submit);
    const client = stubClient({ syncEditorDocument: host.sync, submitEditorDocumentUpdate: submit });
    let author = { sessionId: "first chat" };
    const replica = new DocumentReplica(host.snapshot(), () => client, () => undefined, memoryDocumentOutbox(), () => author);
    replicas.push(replica);
    await replica.initialize();
    replica.replaceLocal("base one");
    author = { sessionId: "second chat" };
    replica.replaceLocal("base one two");
    author = { sessionId: "" };
    await replica.flush();
    // The host records each chat's turn when it accepts the text; the window names only the chat.
    expect(submit.mock.calls.map((call) => call[2].session_id)).toEqual(["first chat", "second chat"]);
    expect(submit.mock.calls.every((call) => !("turn" in call[2]))).toBe(true);
    expect(host.text.toString()).toBe("base one two");
  });

  it("automatically resumes another window's unsent edits and their later dependents", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    identity.value = "first window";
    const { replica: first } = await open(host, outbox);
    first.replaceLocal("base one");
    await first.preserve();
    await first.close(); replicas.splice(replicas.indexOf(first), 1);
    identity.value = "second window";
    const { replica: second } = await open(host, outbox);
    expect(second.text.toString()).toBe("base one");
    second.replaceLocal("base one two");
    await second.preserve();
    await second.close(); replicas.splice(replicas.indexOf(second), 1);
    identity.value = "reopened window";
    const submit = vi.fn(host.submit);
    const { replica: reopened } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    expect(reopened.text.toString()).toBe("base one two");
    await reopened.flush();
    expect(host.text.toString()).toBe("base one two");
    expect(submit.mock.calls.map((call) => call[2].client_id)).toEqual(["first window", "second window"]);
    expect((await outbox.read(host.wire.id)).filter((record) => record.kind === "update")).toEqual([]);
  });

  it("coalesces offline typing without a per-keystroke record limit", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const { replica } = await open(host, outbox);
    for (let count = 1; count <= 5000; count++) {
      replica.replaceLocal("base" + "x".repeat(count));
      if (count % 100 === 0) await replica.preserve();
    }
    expect(replica.capacityBlocked).toBe(false);
    expect((await outbox.read(host.wire.id)).filter((record) => record.kind === "update")).toHaveLength(1);
    await replica.close(); replicas.splice(replicas.indexOf(replica), 1);
    const submit = vi.fn(host.submit);
    const { replica: reopened } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    await reopened.flush();
    expect(host.text.toString()).toBe("base" + "x".repeat(5000));
    expect(submit).toHaveBeenCalledTimes(1);
  });

  it("uses presence and screening events locally but synchronizes a metadata event after a missed edit", async () => {
    const host = new DocumentFixture();
    const sync = vi.fn(host.sync);
    const { replica } = await open(host, memoryDocumentOutbox(), { syncEditorDocument: sync });
    const event = { ...host.snapshot(), content_changed: false, secret_screen_status: "complete" as const,
      participants: [{ client_id: "peer", person_id: "person", ranges: [], main: 0 }] };
    for (let index = 0; index < 20; index++) await replica.receiveEvent(event);
    expect(sync).toHaveBeenCalledTimes(1);
    expect(replica.accepted.participants).toEqual(event.participants);
    expect(replica.accepted.secret_screen_status).toBe("complete");
    host.replace("missed update");
    await replica.receiveEvent({ ...host.snapshot(), content_changed: false });
    expect(sync).toHaveBeenCalledTimes(2);
    expect(replica.text.toString()).toBe("missed update");
  });

  it("refuses an oversized paste before changing the replica or its outbox", async () => {
    const { replica } = await open(new DocumentFixture());
    const view = viewFor(replica);
    view.dispatch({ changes: { from: 0, insert: "x".repeat(8 * 1024 * 1024) } });
    expect(view.state.doc.toString()).toBe("base");
    expect(replica.text.toString()).toBe("base");
    expect(replica.pendingCount).toBe(0);
  });

  it("shows concurrent window edits immediately and preserves the other writer during undo", async () => {
    const host = new DocumentFixture("a🐺z");
    identity.value = "left";
    const { replica: left } = await open(host);
    identity.value = "right";
    const { replica: right } = await open(host);
    const first = viewFor(left);
    const second = viewFor(right);
    first.dispatch({ changes: { from: 1, insert: "left" } });
    second.dispatch({ changes: { from: 3, insert: "right" } });
    expect(left.text.toString()).toBe("aleft🐺z");
    await Promise.all([left.flush(), right.flush()]);
    await Promise.all([left.synchronize(), right.synchronize()]);
    expect(first.state.doc.toString()).toBe("aleft🐺rightz");
    expect(second.state.doc.toString()).toBe(first.state.doc.toString());
    left.stepHistory("undo");
    await left.flush();
    await right.synchronize();
    expect(first.state.doc.toString()).toBe("a🐺rightz");
    expect(second.state.doc.toString()).toBe(first.state.doc.toString());
  });

  it("keeps typing while an agent change arrives without a snapshot replacement", async () => {
    const host = new DocumentFixture("first\nlast\n");
    const { replica } = await open(host);
    const view = viewFor(replica);
    view.dispatch({ changes: { from: 0, insert: "typed " }, selection: { anchor: 6 } });
    host.text.insert(host.text.length, "agent\n");
    host.wire.revision++;
    replica.receive(host.snapshot());
    expect(view.state.doc.toString()).toBe("typed first\nlast\nagent\n");
    expect(view.state.selection.main.head).toBe(6);
    await replica.flush();
    expect(host.text.toString()).toBe(view.state.doc.toString());
  });

  it("retries a lost acknowledgement with the same operation after a reload", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    const submit = vi.fn(async (...args: Parameters<typeof host.submit>) => {
      await host.submit(...args);
      throw new Error("connection ended before acknowledgement");
    });
    const { replica } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    replica.replaceLocal("base edited");
    await expect(replica.flush()).rejects.toThrow("acknowledgement");
    await replica.close(); replicas.splice(replicas.indexOf(replica), 1);
    const { replica: restored } = await open(host, outbox);
    await restored.flush();
    expect(host.wire.revision).toBe(2);
    expect(host.text.toString()).toBe("base edited");
    expect(restored.pendingCount).toBe(0);
  });

  it("retains updates in causal order when storage enumeration is reversed", async () => {
    const host = new DocumentFixture();
    const storage = memoryDocumentOutbox();
    const reversed: DocumentOutbox = { ...storage, read: async (id) => (await storage.read(id)).reverse() };
    const { replica } = await open(host, reversed, { submitEditorDocumentUpdate: vi.fn(async () => {
      throw new Error("offline");
    }) });
    replica.replaceLocal("base one"); replica.replaceLocal("base one two");
    await replica.preserve();
    await replica.close(); replicas.splice(replicas.indexOf(replica), 1);
    const { replica: restored } = await open(host, reversed);
    await restored.flush();
    expect(host.text.toString()).toBe("base one two");
    expect(restored.pendingCount).toBe(0);
  });

  it("automatically resumes preservation and delivery after local storage recovers", async () => {
    vi.useFakeTimers();
    const host = new DocumentFixture();
    const storage = memoryDocumentOutbox();
    let failed = true;
    const outbox = { ...storage, commit: async (records: OutboxRecord[], remove: OutboxRecord[] = []) => {
      if (records.some((record) => record.kind === "update") && failed) throw new Error("disk full");
      await storage.commit(records, remove);
    } };
    const submit = vi.fn(host.submit);
    const { replica } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    replica.replaceLocal("base preserved");
    await expect(replica.flush()).rejects.toThrow("disk full");
    expect(submit).not.toHaveBeenCalled();
    expect(replica.text.toString()).toBe("base preserved");
    expect(replica.preservationBlocked).toBe(true);
    failed = false;
    await vi.advanceTimersByTimeAsync(1500);
    expect(host.text.toString()).toBe("base preserved");
    expect(replica.preservationBlocked).toBe(false);
  });

  it("automatically resynchronizes and retries after interrupted delivery", async () => {
    vi.useFakeTimers();
    const host = new DocumentFixture();
    let online = false;
    const submit = vi.fn(async (...args: Parameters<typeof host.submit>) => {
      if (!online) throw new Error("connection interrupted");
      return host.submit(...args);
    });
    const { replica } = await open(host, memoryDocumentOutbox(), { submitEditorDocumentUpdate: submit });
    replica.replaceLocal("base automatically delivered");
    await vi.advanceTimersByTimeAsync(100);
    expect(replica.status).toBe("error");
    expect(replica.pendingCount).toBeGreaterThan(0);
    online = true;
    await vi.advanceTimersByTimeAsync(1500);
    expect(host.text.toString()).toBe("base automatically delivered");
    expect(replica.pendingCount).toBe(0);
    expect(replica.status).toBe("accepted");
  });

  it("replaces a clean imported epoch without combining retired CRDT identities", async () => {
    const host = new DocumentFixture("retired text with a longer clock");
    const { replica } = await open(host);
    const old = replica.doc;
    host.import("new");
    await replica.synchronize();
    expect(replica.doc).not.toBe(old);
    expect(replica.text.toString()).toBe("new");
    replica.replaceLocal("new typed");
    await replica.flush();
    expect(host.text.toString()).toBe("new typed");
  });

  it("sets pending edits aside one undo away when the host returns an incompatible history", async () => {
    const host = new DocumentFixture();
    const { replica } = await open(host);
    replica.replaceLocal("base pending");
    host.wire.epoch++;
    replica.receive(host.replace("outside"));
    expect(replica.text.toString()).toBe("outside");
    expect(replica.pendingCount).toBe(0);
    await replica.flush();
    expect(host.text.toString()).toBe("outside");
    replica.stepHistory("undo");
    expect(replica.text.toString()).toBe("base pending");
  });

  it("serializes simultaneous flushes without duplicate requests", async () => {
    const host = new DocumentFixture();
    const submit = vi.fn(host.submit);
    const { replica } = await open(host, memoryDocumentOutbox(), { submitEditorDocumentUpdate: submit });
    replica.replaceLocal("base edited");
    await Promise.all([replica.flush(), replica.flush(), replica.flush()]);
    expect(submit).toHaveBeenCalledTimes(1);
  });

  it("ignores an older snapshot after accepting a newer revision", async () => {
    const host = new DocumentFixture();
    const older = host.snapshot();
    const { replica } = await open(host);
    replica.receive(host.replace("newer")); replica.receive(older);
    expect(replica.text.toString()).toBe("newer");
    expect(replica.accepted.revision).toBe(2);
  });
  it("propagates an in-flight command failure through the close barrier", async () => {
    let reject!: (error: Error) => void;
    const held = new Promise<void>((_resolve, fail) => { reject = fail; });
    const operation = runEditorDocumentOperation("command-document", () => held);
    const barrier = flushEditorDocumentDraft("command-document");
    const operationFailure = expect(operation).rejects.toThrow("metadata failed");
    const barrierFailure = expect(barrier).rejects.toThrow("metadata failed");
    reject(new Error("metadata failed"));
    await Promise.all([operationFailure, barrierFailure]);
  });

});


it.each(["unchanged", "changed", "metadata"])("preserves opening bytes when %s sync arrives before outbox initialization", async (arrival) => {
  const host = new DocumentFixture("func main() { /* café orchard */ }\n");
  const outbox = memoryDocumentOutbox();
  let release!: (records: OutboxRecord[]) => void;
  const read = new Promise<OutboxRecord[]>((resolve) => { release = resolve; });
  const changes: string[] = [];
  const client = stubClient({ syncEditorDocument: host.sync, submitEditorDocumentUpdate: host.submit });
  const replica = new DocumentReplica(host.snapshot(), () => client, (current) => changes.push(current.text.toString()),
    { ...outbox, read: () => read });
  replicas.push(replica);
  const opening = replica.initialize();
  expect(replica.initialized).toBe(false);
  expect(() => replica.replaceLocal("premature edit")).toThrow();
  try {
    if (arrival === "changed") host.replace("func main() { /* refreshed orchard */ }\n");
    if (arrival === "metadata") {
      await replica.receiveEvent({ ...host.snapshot(), content_changed: false, secret_screen_status: "complete" });
    } else {
      await replica.synchronize();
    }
    expect(changes).toEqual([]);
  } finally {
    release([]);
  }
  await opening;
  expect(replica.initialized).toBe(true);
  expect(replica.text.toString()).toBe(host.text.toString());
  expect(replica.history.state.doc.toString()).toBe(host.text.toString());
  expect(changes.length).toBeGreaterThan(0);
  expect(changes.every((text) => text === host.text.toString())).toBe(true);
  const view = viewFor(replica);
  expect(view.state.doc.toString()).toBe(host.text.toString());
  replica.replaceLocal(host.text.toString() + "// local edit\n");
  await replica.flush();
  expect(host.text.toString()).toBe(view.state.doc.toString());
});

describe("leaving on unload", () => {
  it("leaves with its identity at once, and not after it has stopped", async () => {
    const leaveEditorDocument = vi.fn(async () => undefined);
    const { replica } = await open(new DocumentFixture(), memoryDocumentOutbox(), { leaveEditorDocument });
    replica.departOnUnload();
    expect(leaveEditorDocument).toHaveBeenCalledWith(replica.accepted.project_id, replica.accepted.id, {
      client_id: replica.clientId, incarnation: replica.incarnation,
    });
    await replica.close();
    leaveEditorDocument.mockClear();
    replica.departOnUnload();
    expect(leaveEditorDocument).not.toHaveBeenCalled();
  });
});

describe("refused edits", () => {
  it("sets refused edits aside one undo away and returns to the host text", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    let refuse = true;
    const submit = vi.fn(async (project: string, id: string, request: Parameters<typeof host.submit>[2]) => {
      if (refuse) throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
      return host.submit(project, id, request);
    });
    const { replica } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    const view = viewFor(replica);
    replica.replaceLocal("base refused");
    await replica.flush();
    expect(submit).toHaveBeenCalledTimes(1);
    expect(replica.text.toString()).toBe("base");
    expect(view.state.doc.toString()).toBe("base");
    expect(replica.pendingCount).toBe(0);
    expect(replica.status).toBe("accepted");
    expect(replica.refusal).toMatch(/4 MiB editor limit.*Undo restores/u);
    expect((await outbox.read(host.wire.id)).filter((record) => record.kind === "update" && !record.acknowledged)).toEqual([]);
    // The refused text is the next undo step, and once the host accepts it the refusal clears.
    refuse = false;
    replica.stepHistory("undo");
    expect(replica.text.toString()).toBe("base refused");
    await replica.flush();
    expect(host.text.toString()).toBe("base refused");
    expect(replica.refusal).toBeNull();
    expect(replica.error).toBeNull();
  });

  it("refuses an edit that would exceed the host's cap before sending it", async () => {
    const host = new DocumentFixture();
    const { replica } = await open(host);
    const submit = vi.spyOn(host, "submit");
    expect(() => replica.replaceLocal("a".repeat(4 * 1024 * 1024 + 1))).toThrow(/4 MiB editor limit/u);
    expect(replica.text.toString()).toBe("base");
    await replica.flush();
    expect(submit).not.toHaveBeenCalled();
  });

  it("sets pending edits aside when the host starts a new epoch", async () => {
    const host = new DocumentFixture();
    const { replica } = await open(host, memoryDocumentOutbox(), { submitEditorDocumentUpdate: vi.fn(async () => { throw new BackendTransportError(new Error("offline"), "unreachable"); }) });
    replica.replaceLocal("base typed offline");
    await replica.preserve();
    expect(replica.pendingCount).toBe(1);
    replica.receive(host.import("rebased"));
    expect(replica.text.toString()).toBe("rebased");
    expect(replica.pendingCount).toBe(0);
    expect(replica.refusal).toMatch(/new history.*Undo restores/u);
    expect(replica.doc.clientID).toBe(replica.accepted.replica_id ?? replica.doc.clientID);
    replica.stepHistory("undo");
    expect(replica.text.toString()).toBe("base typed offline");
  });

  it("removes closed window checkpoints holding a refused edit in one write so reopening does not resurrect it", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    identity.value = "window-a";
    const { replica: closedWindow } = await open(host, outbox);
    closedWindow.replaceLocal("base refused from closed window");
    await closedWindow.preserve({ checkpoint: true });
    await closedWindow.close();
    replicas.splice(replicas.indexOf(closedWindow), 1);

    identity.value = "window-b";
    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const retireSpy = vi.spyOn(outbox, "retireUnchanged");
    const { replica: deliveringWindow } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    expect(deliveringWindow.text.toString()).toBe("base refused from closed window");
    retireSpy.mockClear();

    await deliveringWindow.flush();
    expect(deliveringWindow.text.toString()).toBe("base");
    await vi.waitFor(async () => {
      const remaining = await outbox.read(host.wire.id);
      expect(remaining.filter((record) => record.kind === "checkpoint" && record.clientId === "window-a")).toEqual([]);
      expect(remaining.filter((record) => record.kind === "update" && !record.acknowledged)).toEqual([]);
    });
    const refusalRetire = retireSpy.mock.calls.find(([, expected]) =>
      expected.some((record) => record.kind === "checkpoint" && record.clientId === "window-a"),
    );
    expect(refusalRetire).toBeDefined();
    expect(refusalRetire?.[1]?.some((record) => record.kind === "update")).toBe(true);
    await deliveringWindow.close();
    replicas.splice(replicas.indexOf(deliveringWindow), 1);

    identity.value = "window-c";
    const { replica: reopened } = await open(host, outbox);
    expect(reopened.text.toString()).toBe("base");
  });

  it("keeps a failed refusal removal pending until a later preserve succeeds", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();
    identity.value = "window-a";
    const { replica: closedWindow } = await open(host, outbox);
    closedWindow.replaceLocal("base refused retry");
    await closedWindow.preserve({ checkpoint: true });
    await closedWindow.close();
    replicas.splice(replicas.indexOf(closedWindow), 1);

    identity.value = "window-b";
    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const { replica } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    await replica.preserve();
    const origRetire = outbox.retireUnchanged.bind(outbox);
    let failedRefusal = false;
    const retireSpy = vi.spyOn(outbox, "retireUnchanged").mockImplementation(async (docId, expected) => {
      if (!failedRefusal && expected.some((record) => record.kind === "checkpoint" && record.clientId === "window-a")) {
        failedRefusal = true;
        throw new Error("storage unavailable");
      }
      return origRetire(docId, expected);
    });

    await replica.flush();
    await vi.waitFor(() => expect(failedRefusal).toBe(true));
    await vi.waitFor(() => expect(replica.status).toBe("error"));

    retireSpy.mockImplementation(origRetire);
    await replica.preserve();
    const remaining = await outbox.read(host.wire.id);
    expect(remaining.filter((record) => record.kind === "checkpoint" && record.clientId === "window-a")).toEqual([]);
    expect(remaining.filter((record) => record.kind === "update" && !record.acknowledged)).toEqual([]);
  });

  it("keeps another window's independent saved edits when this window's edit is refused", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();

    // Window B opens first on base; window A writes an independent edit and closes.
    identity.value = "window-b";
    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const { replica: windowB } = await open(host, outbox, { submitEditorDocumentUpdate: submit });

    identity.value = "window-a";
    const { replica: windowA } = await open(host, outbox);
    windowA.replaceLocal("base independent from A");
    await windowA.preserve({ checkpoint: true });
    await windowA.close();
    replicas.splice(replicas.indexOf(windowA), 1);

    // Window B's independent edit is refused.
    identity.value = "window-b";
    windowB.replaceLocal("base refused from B");
    await windowB.preserve();
    await windowB.flush();
    expect(windowB.text.toString()).toBe("base");
    await windowB.close();
    replicas.splice(replicas.indexOf(windowB), 1);

    // Window C opens and still sees window A's independent text, never B's refused edit.
    identity.value = "window-c";
    const { replica: windowC } = await open(host, outbox);
    expect(windowC.text.toString()).toBe("base independent from A");
  });

  it("preserves a new independent record from another window written between failed refusal cleanup and retry", async () => {
    const host = new DocumentFixture();
    const outbox = memoryDocumentOutbox();

    // Window A writes an edit that window B will try to deliver and get refused.
    identity.value = "window-a";
    const { replica: windowA1 } = await open(host, outbox);
    windowA1.replaceLocal("base refused from A1");
    await windowA1.preserve({ checkpoint: true });
    await windowA1.close();
    replicas.splice(replicas.indexOf(windowA1), 1);

    identity.value = "window-b";
    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const { replica: windowB } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    await windowB.preserve();

    const origRetire = outbox.retireUnchanged.bind(outbox);
    let failedOnce = false;
    const retireSpy = vi.spyOn(outbox, "retireUnchanged").mockImplementation(async (docId, expected) => {
      if (!failedOnce) {
        failedOnce = true;
        throw new Error("storage unavailable");
      }
      return origRetire(docId, expected);
    });

    await windowB.flush();
    await vi.waitFor(() => expect(failedOnce).toBe(true));
    await vi.waitFor(() => expect(windowB.status).toBe("error"));

    // Between the failed cleanup and its retry, window A writes a fresh independent edit.
    identity.value = "window-a-fresh";
    const freshOutbox = memoryDocumentOutbox();
    const { replica: windowAFresh } = await open(host, freshOutbox);
    windowAFresh.replaceLocal("base fresh independent");
    await windowAFresh.preserve({ checkpoint: true });
    // Copy windowAFresh's independent records into the shared outbox.
    const freshRecords = await freshOutbox.read(host.wire.id);
    await outbox.commit(freshRecords);
    await windowAFresh.close();
    replicas.splice(replicas.indexOf(windowAFresh), 1);

    retireSpy.mockImplementation(origRetire);
    await windowB.preserve();
    await windowB.close();
    replicas.splice(replicas.indexOf(windowB), 1);

    identity.value = "window-c";
    const { replica: windowC } = await open(host, outbox);
    expect(windowC.text.toString()).toBe("base fresh independent");
  });

  it("delivers another window's independent edit when this window's edit is refused", async () => {
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();

    // Window A writes an independent edit at the start of the document and closes.
    identity.value = "window-a";
    const { replica: windowA } = await open(host, outbox);
    windowA.text.insert(0, "A ");
    await windowA.preserve({ checkpoint: true });
    await windowA.close();
    replicas.splice(replicas.indexOf(windowA), 1);

    // Window B opens on the same outbox (recovering A's pending edit) and makes its own independent edit.
    identity.value = "window-b";
    const submit = vi.fn(async (projectId: string, documentId: string, body: Parameters<typeof host.submit>[2]) => {
      if (body.client_id === "window-b") {
        throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
      }
      return host.submit(projectId, documentId, body);
    });
    const { replica: windowB } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    windowB.text.insert(windowB.text.length, " B");
    await windowB.preserve();

    await windowB.flush();

    expect(windowB.refusal).toContain("refused");
    expect(host.text.toString()).toBe("A base");
    expect(windowB.text.toString()).toBe("A base");
    await vi.waitFor(async () => {
      const remaining = await outbox.read(host.wire.id);
      expect(remaining.filter((record) => record.kind === "update" && !record.acknowledged)).toEqual([]);
    });
  });

  it("retires a chain of 3 same-client edits without cross-references when the first is refused", async () => {
    const host = new DocumentFixture("abcd");
    const outbox = memoryDocumentOutbox();
    identity.value = "window-chain";

    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const { replica } = await open(host, outbox, { submitEditorDocumentUpdate: submit });

    // Three separate edits by the same client referencing only accepted base positions (no cross-references).
    replica.text.insert(0, "1");
    await replica.preserve();
    replica.text.insert(3, "2");
    await replica.preserve();
    replica.text.insert(replica.text.length, "3");
    await replica.preserve();
    expect(replica.text.toString()).toBe("1ab2cd3");

    await replica.flush();

    expect(submit).toHaveBeenCalledTimes(1);
    expect(replica.text.toString()).toBe("abcd");
    expect(replica.refusal).toContain("3 edits");
    await vi.waitFor(async () => {
      const remaining = await outbox.read(host.wire.id);
      expect(remaining.filter((record) => record.kind === "update" && !record.acknowledged)).toEqual([]);
    });
  });

  it("re-reads and retries refusal removal when another window's record changes between read and retireUnchanged", async () => {
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();

    identity.value = "window-a";
    const { replica: windowA } = await open(host, outbox);
    windowA.replaceLocal("base refused from A");
    await windowA.preserve({ checkpoint: true });
    await windowA.close();
    replicas.splice(replicas.indexOf(windowA), 1);

    identity.value = "window-b";
    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const { replica: windowB } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    await windowB.preserve();

    const origRetire = outbox.retireUnchanged.bind(outbox);
    let mutatedOnce = false;
    const retireSpy = vi.spyOn(outbox, "retireUnchanged").mockImplementation(async (docId, expected) => {
      if (!mutatedOnce) {
        const foreignCheckpoint = expected.find(
          (record): record is Extract<typeof record, { kind: "checkpoint" }> =>
            record.kind === "checkpoint" && record.clientId === "window-a",
        );
        if (foreignCheckpoint) {
          mutatedOnce = true;
          await outbox.put({ ...foreignCheckpoint, incarnation: `${foreignCheckpoint.incarnation}-updated` });
        }
      }
      return origRetire(docId, expected);
    });

    await windowB.flush();
    await vi.waitFor(async () => {
      const remaining = await outbox.read(host.wire.id);
      expect(remaining.filter((record) => record.kind === "checkpoint" && record.clientId === "window-a")).toEqual([]);
      expect(remaining.filter((record) => record.kind === "update" && !record.acknowledged)).toEqual([]);
    });
    expect(mutatedOnce).toBe(true);
    expect(retireSpy.mock.calls.length).toBeGreaterThanOrEqual(2);
  });

  it("schedules recovery to finish refusal cleanup when another window mutates a record more than three times", async () => {
    vi.useFakeTimers();
    try {
      const host = new DocumentFixture("base");
      const outbox = memoryDocumentOutbox();

      identity.value = "window-a";
      const { replica: windowA } = await open(host, outbox);
      windowA.replaceLocal("base refused repeated");
      await windowA.preserve({ checkpoint: true });
      await windowA.close();
      replicas.splice(replicas.indexOf(windowA), 1);

      identity.value = "window-b";
      const submit = vi.fn(async () => {
        throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
      });
      const { replica: windowB } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
      await windowB.preserve();

      const origRetire = outbox.retireUnchanged.bind(outbox);
      let mutations = 0;
      const retireSpy = vi.spyOn(outbox, "retireUnchanged").mockImplementation(async (docId, expected) => {
        if (mutations < 4) {
          const foreignCheckpoint = expected.find(
            (record): record is Extract<typeof record, { kind: "checkpoint" }> =>
              record.kind === "checkpoint" && record.clientId === "window-a",
          );
          if (foreignCheckpoint) {
            mutations += 1;
            await outbox.put({ ...foreignCheckpoint, incarnation: `${foreignCheckpoint.incarnation}-m${mutations}` });
          }
        }
        return origRetire(docId, expected);
      });

      await windowB.flush();
      await vi.advanceTimersByTimeAsync(0);
      // Initial 3 attempts were exhausted; the scheduled recovery timer must finish cleanup automatically.
      expect(mutations).toBe(3);

      await vi.advanceTimersByTimeAsync(2000);
      const remaining = await outbox.read(host.wire.id);
      expect(remaining.filter((record) => record.kind === "checkpoint" && record.clientId === "window-a")).toEqual([]);
      expect(remaining.filter((record) => record.kind === "update" && !record.acknowledged)).toEqual([]);
      expect(mutations).toBe(4);
      expect(retireSpy.mock.calls.length).toBeGreaterThanOrEqual(5);
    } finally {
      vi.useRealTimers();
    }
  });

  it("removes readable refused records beside an unreadable record and reports the unreadable record only once", async () => {
    const host = new DocumentFixture("base");
    const outbox = memoryDocumentOutbox();

    identity.value = "window-a";
    const { replica: windowA } = await open(host, outbox);
    windowA.replaceLocal("base readable refused");
    await windowA.preserve({ checkpoint: true });
    await windowA.close();
    replicas.splice(replicas.indexOf(windowA), 1);

    identity.value = "window-b";
    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const { replica: windowB } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    await windowB.preserve();

    // Seed a corrupt foreign update next to window-a's readable refused records.
    await outbox.put({
      kind: "update",
      documentId: host.wire.id,
      projectId: host.wire.project_id,
      rootId: host.wire.root_id,
      fileId: host.wire.file_id,
      path: host.wire.path,
      clientId: "window-corrupt",
      replicaId: 99999,
      epoch: host.wire.epoch,
      operationId: "op-corrupt-1",
      update: "!!!not-valid-base64!!!",
      acknowledged: false,
      sequence: 1,
      sessionId: "session-1",
    });

    const errors: string[] = [];
    const unsubscribe = windowB.subscribe(() => {
      if (windowB.error) errors.push(windowB.error);
    });
    try {
      await windowB.flush();
      await vi.waitFor(async () => {
        const remaining = await outbox.read(host.wire.id);
        expect(remaining.filter((record) => record.kind === "checkpoint" && record.clientId === "window-a")).toEqual([]);
        expect(remaining.filter((record) => record.kind === "update" && record.clientId === "window-a")).toEqual([]);
      });
      // Unreadable record stays in storage (not removable) and was reported.
      const remaining = await outbox.read(host.wire.id);
      expect(remaining.some((record) => record.kind === "update" && record.operationId === "op-corrupt-1")).toBe(true);
      expect(errors.length).toBeGreaterThan(0);

      // A later preserve must not keep re-reporting the same unreadable record.
      const countAfterFirst = errors.length;
      windowB.error = null;
      await windowB.preserve();
      expect(errors.length).toBe(countAfterFirst);
      expect(windowB.error).toBeNull();
    } finally {
      unsubscribe();
    }
  });

  it("removes a merged deletion record by contained operation ID without removing an independent deletion of the same text", async () => {
    const host = new DocumentFixture("hello world");
    const outbox = memoryDocumentOutbox();

    // Window A produces a delete-only edit and preserves it.
    identity.value = "window-a";
    const { replica: windowA } = await open(host, outbox);
    windowA.text.delete(5, 6);
    await windowA.preserve();
    const aUpdates = (await outbox.read(host.wire.id)).filter(
      (record): record is Extract<typeof record, { kind: "update" }> =>
        record.kind === "update" && record.clientId === "window-a",
    );
    expect(aUpdates).toHaveLength(1);
    const deleteOp = aUpdates[0]!;
    await windowA.close();
    replicas.splice(replicas.indexOf(windowA), 1);

    // Window B opens, recovering window A's delete-only operation.
    identity.value = "window-b";
    const submit = vi.fn(async () => {
      throw new LycaonApiError("content exceeds the 4 MiB editor cap", 413, "source_content_too_large");
    });
    const { replica: windowB } = await open(host, outbox, { submitEditorDocumentUpdate: submit });
    await windowB.preserve();

    // Another window merged window A's delete-only op into a new record carrying mergedOperationIds.
    await outbox.put({
      ...deleteOp,
      clientId: "window-merged",
      operationId: "op-merged-delete",
      mergedOperationIds: [deleteOp.operationId],
    });
    // A separate window independently deleted the exact same text (" world") with its own operation ID.
    const indepOutbox = memoryDocumentOutbox();
    identity.value = "window-indep";
    const { replica: windowIndep } = await open(host, indepOutbox);
    windowIndep.text.delete(5, 6);
    await windowIndep.preserve();
    const indepRecords = (await indepOutbox.read(host.wire.id)).filter(
      (record): record is Extract<typeof record, { kind: "update" }> =>
        record.kind === "update" && record.clientId === "window-indep",
    );
    expect(indepRecords).toHaveLength(1);
    await outbox.put(indepRecords[0]!);
    await windowIndep.close();
    replicas.splice(replicas.indexOf(windowIndep), 1);

    identity.value = "window-b";
    await windowB.flush();
    await vi.waitFor(async () => {
      const remaining = await outbox.read(host.wire.id);
      expect(remaining.some((record) => record.kind === "update" && record.operationId === "op-merged-delete")).toBe(false);
      expect(remaining.some((record) => record.kind === "update" && record.operationId === deleteOp.operationId)).toBe(false);
    });
    // Independent deletion of the same text must survive untouched.
    const remaining = await outbox.read(host.wire.id);
    expect(remaining.some((record) => record.kind === "update" && record.operationId === indepRecords[0]!.operationId)).toBe(true);
  });
});
