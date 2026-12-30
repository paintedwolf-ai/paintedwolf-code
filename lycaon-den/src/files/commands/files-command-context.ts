import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import type { EditorView } from "@codemirror/view";
import type { CommandSelection } from "../../contributions/dispatch.ts";
import { bufferCommandCheckout } from "../source/files-checkout-scope.ts";
import type { ShellEditorFacts } from "../../contributions/shell-facts.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import { selectionLines } from "../../components/source/editor/selection-lines.ts";
import { editorSymbolTarget } from "../editor/editor-symbol-target.ts";
import { findingOverlappingRange } from "../editor/files-editor-findings.ts";

/** Command coordinates follow the visible editor selection. */
export function filesCommandContext(buffer: Pick<FileBuffer, "key" | "kind" | "rootId" | "path" | "documentRevision" | "writable" | "language"> & Partial<Pick<FileBuffer, "workspaceKey" | "jobId" | "worktreeId" | "branchId" | "checkoutUnavailable">>, view: EditorView): {
  facts: ShellEditorFacts;
  context: CommandSelection;
} {
  const selection = view.state.selection.main;
  const { first: startLine, last: endLine } = selectionLines(view.state.doc, selection);
  const target = editorSymbolTarget(view.state, { source: "caret" });
  const symbol = target.kind === "symbol" ? target.symbol : null;
  const findingId = findingOverlappingRange(buffer.key, startLine, endLine)?.fingerprints.primary ?? null;
  const isWorker = isWorkerFileBuffer(buffer);
  const checkout = bufferCommandCheckout(buffer);
  return {
    facts: {
      active: true,
      editable: !isWorker && !view.state.readOnly && buffer.writable !== false,
      hasSelection: !selection.empty,
      symbol,
      findingId,
      language: buffer.language?.path === buffer.path ? buffer.language.name : null,
    },
    context: {
      ...(checkout !== undefined ? { checkout } : {}),
      root_id: buffer.rootId,
      path: buffer.path,
      ...(buffer.documentRevision != null ? { document_revision: buffer.documentRevision } : {}),
      start_line: startLine,
      ...(!selection.empty ? { end_line: endLine } : {}),
      ...(symbol ? { symbol } : {}),
      ...(findingId ? { finding_id: findingId } : {}),
    },
  };
}
