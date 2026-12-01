import { applyEditorEditingStyle } from "../../components/source/editor/editor-editing-style.ts";
import { editorKeymapPref, editorTabMovesFocusPref } from "../../settings/editor/editor-prefs.ts";
import { filesBufferText } from "../documents/files-buffer-state.ts";
import type { SourceReaderHandle } from "../../components/source/reader/SourceReader.tsx";
import { editorReplica } from "../documents/editor-document.ts";
import { EditorView } from "@codemirror/view";
import { createEffect, onCleanup, untrack } from "solid-js";
import { contributionFrame } from "../../contributions/contribution-store.ts";
import { shortcutOverrides } from "../../settings/system/shortcut-prefs.ts";
import { applyEditorCommandBridge, applyEditorDisplayPrefs } from "../../components/source/editor/codemirror-theme.ts";
import { applyBufferReveal, hasPendingReveal } from "./files-editor-reveal.ts";
import { setLineGutterRestoreHandler } from "../../components/source/annotations/line-gutter.ts";
import { setScopeDeletedLines } from "../../components/source/diff/scope-diff.ts";
import { getDeletedLines } from "../review/review-pane.ts";
import { setSecretScreen } from "../../components/source/secrets/secret-span-decorations.ts";
import { currentDisplayPrefs } from "./files-editor-display.ts";
import { getFilesEditorView, getFilesEditorViewDoc, isFilesEditorViewDocDirty, settleFilesEditorView } from "./files-editor-host.ts";
import { clearFilesEditorSecretScreen, filesEditorSecretScreen } from "./files-editor-secret-screen.ts";
import type { DiffLineHunk } from "../review/line-diff.ts";
import { clearFilesBufferReveal } from "../documents/project-files-buffers.ts";
import type { FilesEditorScope } from "../components/files-scope.ts";

export function observeEditorDocumentPresentation(options: Pick<FilesEditorScope, "projectId" | "buffer" | "currentView" | "editorView" | "chromeReady"> & {
  activeReaderHandle: () => SourceReaderHandle | undefined;
  activeEditorView: () => EditorView | undefined;
}) {
  createEffect(() => {
    const buffer = options.buffer();
    if (editorReplica(buffer.documentId) || buffer.loadError) return;
    const view = options.editorView();
    return view ? { view, draft: filesBufferText(buffer), projectId: options.projectId(), key: buffer.key } : undefined;
  }, (current) => {
    if (!current) return;
    const { view, draft, projectId, key } = current;
    if (draft === getFilesEditorViewDoc(projectId, key) || isFilesEditorViewDocDirty(projectId, key)) return;
    const live = view.state.doc.toString();
    settleFilesEditorView(projectId, key);
    if (draft === live) return;
    const head = Math.min(view.state.selection.main.head, draft.length);
    view.dispatch({
      changes: { from: 0, to: view.state.doc.length, insert: draft },
      selection: { anchor: head },
    });
  });

  // Reveal targets are consumed once.
  createEffect(() => {
    const buffer = options.buffer();
    if (buffer.loading || !hasPendingReveal(buffer)) return;
    return {
      projectId: options.projectId(), key: buffer.key, buffer, reveal: buffer.revealLine,
      revealColumn: buffer.revealColumn, revealFocus: buffer.revealFocus,
      reader: options.activeReaderHandle(), view: options.activeEditorView(),
    };
  }, (request) => {
    if (!request) return;
    const { projectId, key, buffer, reveal, revealColumn, revealFocus, reader, view } = request;
    if (reader) {
      if (reveal == null) reader.focus();
      else void reader.revealLine(reveal, revealColumn ?? undefined).then(() => {
        // Delayed content takes focus only if it remains unclaimed.
        if (revealFocus && (!document.activeElement || document.activeElement === document.body)) reader.focus();
      });
    } else if (view) untrack(() => applyBufferReveal(view, buffer));
    else return;
    clearFilesBufferReveal(projectId, key);
  });

  createEffect(() => ({
    prefs: currentDisplayPrefs(options.buffer()),
    view: options.chromeReady() ? options.editorView() : undefined,
  }), ({ prefs, view }) => {
    if (view) applyEditorDisplayPrefs(view, prefs);
  });

  createEffect(() => ({
    style: editorKeymapPref(), tabFocus: editorTabMovesFocusPref(), view: options.editorView(),
  }), ({ style, tabFocus, view }) => {
    if (view) applyEditorEditingStyle(view, style, tabFocus);
  });

  createEffect(() => ({ frame: contributionFrame(), overrides: shortcutOverrides(), view: options.editorView() }),
    ({ overrides, view }) => {
      if (view) untrack(() => applyEditorCommandBridge(view, overrides), false);
    });

}

export function observeEditorDocumentMarks(options: Pick<FilesEditorScope, "projectId" | "buffer" | "editorView"> & {
  rejectHunk: () => ((hunk: DiffLineHunk) => void) | undefined;
  deletedLines: () => ReturnType<typeof getDeletedLines>;
}) {
  // Hunk rejection uses the saved file and waits for unsaved edits.
  createEffect(() => ({
    view: options.editorView(), reject: options.buffer().dirty ? undefined : options.rejectHunk(),
  }), ({ view, reject }) => {
    if (view) setLineGutterRestoreHandler(view, reject ? { onReject: reject } : null);
  });

  createEffect(() => ({ view: options.editorView(), deleted: options.deletedLines() }), ({ view, deleted }) => {
    if (view) setScopeDeletedLines(view, deleted);
  });

  // Host screens replace secret marks; edits map their existing ranges.
  createEffect(() => {
    const key = options.buffer().key;
    return { screen: filesEditorSecretScreen(key), view: options.editorView(),
      projectId: options.projectId(), key };
  }, ({ screen, view, projectId, key }) => {
    const displayed = view ?? getFilesEditorView(projectId, key);
    if (displayed) setSecretScreen(displayed, screen ?? null);
  });
  onCleanup(() => clearFilesEditorSecretScreen(options.buffer().key));
}
