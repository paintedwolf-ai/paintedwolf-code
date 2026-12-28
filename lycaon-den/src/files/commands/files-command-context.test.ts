// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { afterEach, describe, expect, it } from "vitest";
import { createMemo, createRoot, flush } from "solid-js";
import { filesCommandContext } from "./files-command-context.ts";
import { beginFilesEditorAttach, completeFilesEditorAttach, mountedFilesEditorView,
  notifyFilesEditorViewChanged, resetFilesEditorHostForTests, setFilesEditorPresented,
  softDetachFilesEditor } from "../editor/files-editor-host.ts";
import { createSourceEditorState } from "../../components/source/editor/codemirror-theme.ts";
import { clearFilesEditorFindings, setFilesEditorFindings } from "../editor/files-editor-findings.ts";
import { buildAppMenuSpec } from "../../shortcuts/app-menu-model.ts";
import { ALL_SHELL_FACTS, seedStockFrame, stockId } from "../../contributions/stock-frame-test.ts";
import { resetContributionStoreForTest } from "../../contributions/contribution-store.ts";
import { filesContextMenuItems } from "./project-files-context-menu.ts";
import type { SecurityFinding } from "../../api/types.ts";

const buffer = { key: "file", kind: "text" as const, rootId: "root", path: "orchard.ts", documentRevision: 7, writable: true };
afterEach(() => {
  clearFilesEditorFindings(buffer.key);
  resetFilesEditorHostForTests();
  resetContributionStoreForTest();
});

function attach(doc: string) {
  const host = document.createElement("div");
  const handlers = { onCursorChange: notifyFilesEditorViewChanged };
  const view = new EditorView({ state: createSourceEditorState({ surface: "files", doc, handlers }), parent: host });
  completeFilesEditorAttach({ projectId: "project", key: buffer.key, path: buffer.path, view, handlers, host });
  return { view, host };
}

describe("editor command targets", () => {
  it("uses only host grammar metadata for the current path", () => {
    const { view } = attach("orchard");
    const language = { path: buffer.path, name: "typescript" };
    expect(filesCommandContext({ ...buffer, language }, view).facts.language).toBe("typescript");
    expect(filesCommandContext({ ...buffer, path: "orchard.py", language }, view).facts.language).toBeNull();
    expect(filesCommandContext(buffer, view).facts.language).toBeNull();
  });
  it("republishes selection facts when the anchor moves but the caret stays put", () => {
    const { view } = attach("orchard");
    view.dispatch({ selection: { anchor: 7 } });
    const { selected, dispose } = createRoot((dispose) => ({
      dispose,
      selected: createMemo(() => {
        const mounted = mountedFilesEditorView("project", buffer.key);
        return mounted ? filesCommandContext(buffer, mounted).facts.hasSelection : false;
      }),
    }));
    try {
      expect(selected()).toBe(false);
      view.dispatch({ selection: { anchor: 0, head: 7 } });
      flush();
      expect(selected()).toBe(true);
      view.dispatch({ selection: { anchor: 7 } });
      flush();
      expect(selected()).toBe(false);
    } finally {
      dispose();
    }
  });
  it.each([{ anchor: 0, head: 4 }, { anchor: 4, head: 0 }])("keeps exclusive line boundaries for $anchor → $head", (selection) => {
    const { view } = attach("one\ntwo\nthree");
    view.dispatch({ selection });
    const target = filesCommandContext(buffer, view);
    expect(target.facts.hasSelection).toBe(true);
    expect(target.context).toEqual({ root_id: "root", path: "orchard.ts", document_revision: 7, start_line: 1, end_line: 1 });
  });

  it("distinguishes a caret from a selection on the same line and retains symbol coordinates", () => {
    const { view } = attach("orchard");
    view.dispatch({ selection: { anchor: 7 } });
    expect(filesCommandContext(buffer, view).context).not.toHaveProperty("end_line");
    view.dispatch({ selection: { anchor: 0, head: 7 } });
    const target = filesCommandContext(buffer, view);
    expect(target.facts).toMatchObject({ hasSelection: true, symbol: "orchard" });
    expect(target.context).toMatchObject({ symbol: "orchard", start_line: 1, end_line: 1 });
  });

  it("removes unavailable views and restores the same retained selection on reattachment", () => {
    const { view, host } = attach("orchard");
    view.dispatch({ selection: { anchor: 0, head: 7 } });
    expect(mountedFilesEditorView("other-project", buffer.key)).toBeNull();
    setFilesEditorPresented("project", buffer.key, false);
    expect(mountedFilesEditorView("project", buffer.key)).toBeNull();
    setFilesEditorPresented("project", buffer.key, true);
    softDetachFilesEditor("project", buffer.key, host);
    expect(mountedFilesEditorView("project", buffer.key)).toBeNull();
    beginFilesEditorAttach({ projectId: "project", key: buffer.key, path: buffer.path, draft: "orchard", host });
    expect(mountedFilesEditorView("project", buffer.key)).toBe(view);
    expect(filesCommandContext(buffer, view).facts.hasSelection).toBe(true);
  });

  it("does not claim a read-only view can edit", () => {
    const { view } = attach("orchard");
    view.setState(EditorState.create({ doc: "orchard", extensions: EditorState.readOnly.of(true) }));
    expect(filesCommandContext(buffer, view).facts.editable).toBe(false);
  });

  it("aligns app Edit Fix this finding eligibility with the editor context menu for overlapping vs non-overlapping findings", () => {
    const { view } = attach("one\ntwo\nthree");
    const finding = {
      id: "finding-1",
      fingerprints: { primary: "fp-finding-1" },
      locations: [{ start_line: 2, end_line: 2 }],
    } as unknown as SecurityFinding;
    setFilesEditorFindings(buffer.key, [{ line: 2, severity: "high", count: 1, findings: [finding] }]);

    const editFixEnabled = () =>
      buildAppMenuSpec({ platform: "macos" })
        .find((section) => section.menu === "edit")
        ?.groups.flat()
        .find((item) => item.id === stockId("editor-verb-fix-finding"))?.enabled;
    const contextMenuHasFix = (hasFinding: boolean) => {
      const items = filesContextMenuItems(
        { surface: "editor", hasSelection: true, textEdit: null },
        {
          editorCopyAsShown: () => undefined,
          editorCopyPath: () => undefined,
          editorCopyRelativePath: () => undefined,
          editorAddSelectionToChat: () => undefined,
          editorSymbol: null,
          editorSelectionVerb: () => undefined,
          editorEmphasizeScope: () => undefined,
          editorSecret: null,
          editorHasFinding: hasFinding,
          addSelectionShortcutHint: "",
        },
      ) ?? [];
      return items.some(
        (item) =>
          item.testId === "files-ctx-editor-fix-finding" ||
          (item.submenu?.some((child) => child.testId === "files-ctx-editor-fix-finding") ?? false),
      );
    };

    // Selection on line 1 (outside the line-2 finding): both app Edit and context menu disallow Fix this finding.
    view.dispatch({ selection: { anchor: 0, head: 3 } });
    const outside = filesCommandContext(buffer, view);
    expect(outside.facts.findingId).toBeNull();
    expect(outside.context).not.toHaveProperty("finding_id");
    seedStockFrame({ ...ALL_SHELL_FACTS, filesStageActive: true, editor: outside.facts });
    expect(editFixEnabled()).toBe(false);
    expect(contextMenuHasFix(outside.facts.findingId !== null)).toBe(false);

    // Selection on line 2 (overlapping the finding): both app Edit and context menu enable Fix this finding.
    view.dispatch({ selection: { anchor: 4, head: 7 } });
    const inside = filesCommandContext(buffer, view);
    expect(inside.facts.findingId).toBe("fp-finding-1");
    expect(inside.context.finding_id).toBe("fp-finding-1");
    seedStockFrame({ ...ALL_SHELL_FACTS, filesStageActive: true, editor: inside.facts });
    expect(editFixEnabled()).toBe(true);
    expect(contextMenuHasFix(inside.facts.findingId !== null)).toBe(true);
  });
});
