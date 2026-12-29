// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { EditorSelection, EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { memoryDocumentOutbox } from "../../test/memory-document-outbox.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { DocumentReplica } from "../documents/document-replica.ts";
import { filesCollaborationExtension, rebindFilesCollaboration } from "./files-editor-collaboration.ts";

describe("editor collaboration attachment", () => {
  it.each(["", "prefix\n"])("preserves live selections when late attachment adds %j", async (prefix) => {
    const host = new DocumentFixture(prefix + "ab\ncd");
    const client = stubClient({ syncEditorDocument: host.sync, submitEditorDocumentUpdate: host.submit });
    const replica = new DocumentReplica(host.snapshot(), () => client, () => {}, memoryDocumentOutbox());
    await replica.initialize();
    const view = new EditorView({ state: EditorState.create({ doc: "ab\ncd",
      extensions: [EditorState.allowMultipleSelections.of(true), filesCollaborationExtension(undefined)] }) });
    try {
      view.dispatch({ selection: EditorSelection.create([EditorSelection.cursor(1), EditorSelection.range(4, 3)], 1) });
      rebindFilesCollaboration(view, replica);
      expect(view.state.doc.toString()).toBe(prefix + "ab\ncd");
      expect(view.state.selection.toJSON()).toEqual(EditorSelection.create([
        EditorSelection.cursor(prefix.length + 1), EditorSelection.range(prefix.length + 4, prefix.length + 3),
      ], 1).toJSON());
      expect(replica.history.state.selection.eq(view.state.selection)).toBe(true);
    } finally { view.destroy(); await replica.close(); }
  });

  it("upgrades the painted view, recovers edits, and detaches a retired replica", async () => {
    const host = new DocumentFixture("recovered text");
    const client = stubClient({ syncEditorDocument: host.sync, submitEditorDocumentUpdate: host.submit });
    const replica = new DocumentReplica(host.snapshot(), () => client, () => {}, memoryDocumentOutbox());
    await replica.initialize();
    const parent = document.createElement("div");
    document.body.append(parent);
    const view = new EditorView({ parent, state: EditorState.create({ doc: "source text", extensions: filesCollaborationExtension(undefined) }) });
    const content = view.contentDOM;
    try {
      rebindFilesCollaboration(view, replica);
      expect(view.contentDOM).toBe(content);
      expect(view.state.doc.toString()).toBe("recovered text");
      view.dispatch({ changes: { from: view.state.doc.length, insert: " edited" }, userEvent: "input.type" });
      await replica.flush();
      expect(host.text.toString()).toBe("recovered text edited");
      rebindFilesCollaboration(view, undefined);
      await replica.close();
      view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: "replacement" } });
      expect(view.state.doc.toString()).toBe("replacement");
      expect(view.contentDOM).toBe(content);
    } finally {
      view.destroy();
      parent.remove();
      await replica.close();
    }
  });

  it("severs both directions of collaboration while replica and view remain alive, then resumes on reattach", async () => {
    const host = new DocumentFixture("initial shared");
    const client = stubClient({ syncEditorDocument: host.sync, submitEditorDocumentUpdate: host.submit });
    const replica = new DocumentReplica(host.snapshot(), () => client, () => {}, memoryDocumentOutbox());
    await replica.initialize();
    const view = new EditorView({ state: EditorState.create({ doc: "", extensions: filesCollaborationExtension(undefined) }) });
    try {
      rebindFilesCollaboration(view, replica);
      expect(view.state.doc.toString()).toBe("initial shared");

      // Detach while BOTH replica and view remain alive.
      rebindFilesCollaboration(view, undefined);

      // View -> Replica must be severed: view edits must not reach replica or host.
      view.dispatch({ changes: { from: view.state.doc.length, insert: " local-detached" }, userEvent: "input.type" });
      await replica.flush();
      expect(view.state.doc.toString()).toBe("initial shared local-detached");
      expect(host.text.toString()).toBe("initial shared");
      expect(replica.text.toString()).toBe("initial shared");

      // Replica -> View must be severed: live replica updates must not mutate the detached view.
      replica.doc.transact(() => {
        replica.text.insert(replica.text.length, " remote-live");
      }, "remote");
      expect(replica.text.toString()).toBe("initial shared remote-live");
      expect(view.state.doc.toString()).toBe("initial shared local-detached");

      // Positive control: reattaching synchronizes the view with the live replica and restores sync.
      rebindFilesCollaboration(view, replica);
      expect(view.state.doc.toString()).toBe("initial shared remote-live");
      view.dispatch({ changes: { from: view.state.doc.length, insert: " reattached" }, userEvent: "input.type" });
      await replica.flush();
      expect(host.text.toString()).toBe("initial shared remote-live reattached");
    } finally {
      view.destroy();
      await replica.close();
    }
  });
});
