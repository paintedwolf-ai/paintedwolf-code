import { isolateHistory } from "@codemirror/commands";
import type { EditorState, Text } from "@codemirror/state";
import type { EditorView } from "@codemirror/view";
import { hunkRestoreChange, type DiffLineHunk } from "../../../files/review/line-diff.ts";
import { editorScopeDiffOriginalDoc } from "./scope-diff.ts";

export const RESTORE_LINES_LABEL = "Restore these lines";

/** Changed lines with the two texts their line numbers count in. */
export type RestorableLines = { hunk: DiffLineHunk; doc: Text; original: Text };

/** Whether the editor still shows the text and the comparison the lines were read from. */
export function restorableNow(state: EditorState, lines: RestorableLines): boolean {
  return state.doc === lines.doc && editorScopeDiffOriginalDoc(state) === lines.original;
}

/**
 * Puts the original lines back as one edit, like typing: the other lines and the
 * file on disk stay as they are. The caret returns to the editor, so Undo takes
 * back this edit.
 */
export function restoreLines(view: EditorView, lines: RestorableLines): void {
  if (view.state.readOnly || view.state.doc !== lines.doc) return;
  view.dispatch({
    changes: hunkRestoreChange(lines.doc, lines.original, lines.hunk),
    userEvent: "input.restore",
    annotations: isolateHistory.of("full"),
  });
  view.focus();
}
