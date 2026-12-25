import type { Text } from "@codemirror/state";
import type { EditorView } from "@codemirror/view";
import { For, Show, createMemo, createSignal } from "solid-js";
import { computeDiffHunks, hunkRestoreChange } from "../../../files/review/line-diff.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { Scrollport } from "../../primitives/Scrollport.tsx";
import { RESTORE_LINES_LABEL, restoreLines, type RestorableLines } from "../diff/restore-lines.ts";

export type HunkReviewTarget = {
  projectId: string;
  bufferKey: string;
  /** The open document's text when the action started. */
  original: Text;
};

type Props = {
  original: Text;
  /** The editor showing the document, or null while another file is shown. */
  view: EditorView | null;
  onClose: () => void;
};

/** Compares the open document with its text before the action, so typing after the action stays. */
export function HunkReviewPanel(props: Props) {
  // Accepted changes become part of the original.
  const [original, setOriginal] = createSignal<Text>(props.original);
  const doc = createMemo(() => props.view?.state.doc ?? null);
  const pending = createMemo(() => {
    const text = doc();
    return text ? reviewedChanges(original(), text) : [];
  });

  const accept = (lines: RestorableLines) => {
    const { beforeStart, beforeEnd, afterStart, afterEnd } = lines.hunk;
    const change = hunkRestoreChange(lines.original, lines.doc, {
      kind: "change", beforeStart: afterStart, beforeEnd: afterEnd, afterStart: beforeStart, afterEnd: beforeEnd,
    });
    const next = lines.original.replace(change.from, change.to, change.insert);
    setOriginal(next);
    if (reviewedChanges(next, lines.doc).length === 0) props.onClose();
  };

  const restore = (lines: RestorableLines) => {
    const view = props.view;
    if (!view) return;
    restoreLines(view, lines);
    if (reviewedChanges(lines.original, view.state.doc).length === 0) props.onClose();
  };

  return (
    <Show when={doc()}>
      <div
        class="flex max-h-72 flex-col border-t border-[var(--den-border)] bg-[var(--den-surface)]"
        data-testid="hunk-review-panel"
        role="region"
        aria-label="Review applied edits"
      >
        <div class="flex items-center justify-between gap-2 px-3 py-2 text-sm">
          <p class="text-[var(--den-text)]">Applied. Accept each change or restore its lines.</p>
          <DenButton variant="ghost" data-testid="hunk-review-done" onClick={() => props.onClose()}>
            Done
          </DenButton>
        </div>
        <Scrollport class="min-h-0 flex-1" contentClass="px-2 pb-2">
          <For each={pending()}>
            {(lines, i) => (
              <div
                class="mb-2 rounded border border-[var(--den-border)] p-2"
                data-testid="hunk-review-row"
                data-hunk-index={i()}
              >
                <div class="mb-1 flex items-center justify-end gap-2">
                  <DenButton variant="ghost" data-testid="hunk-review-accept" onClick={() => accept(lines)}>
                    Accept
                  </DenButton>
                  <Show when={props.view?.state.readOnly === false}>
                    <DenButton variant="ghost" data-testid="hunk-review-restore" onClick={() => restore(lines)}>
                      {RESTORE_LINES_LABEL}
                    </DenButton>
                  </Show>
                </div>
                <Scrollport
                  axis="both"
                  contentAs="pre"
                  contentClass="font-mono text-[11px] leading-snug whitespace-pre-wrap text-[var(--den-text-muted)]"
                >
                  {hunkPreview(lines)}
                </Scrollport>
              </div>
            )}
          </For>
          <Show when={pending().length === 0}>
            <p class="px-1 text-xs text-[var(--den-text-muted)]">No changes left.</p>
          </Show>
        </Scrollport>
      </div>
    </Show>
  );
}

function reviewedChanges(original: Text, doc: Text): RestorableLines[] {
  return computeDiffHunks(original, doc)
    .filter((hunk) => hunk.kind === "change")
    .map((hunk) => ({ hunk, doc, original }));
}

function hunkPreview({ hunk, doc, original }: RestorableLines): string {
  return [
    ...prefixed("- ", original, hunk.beforeStart, hunk.beforeEnd),
    ...prefixed("+ ", doc, hunk.afterStart, hunk.afterEnd),
  ].join("\n");
}

function prefixed(prefix: string, text: Text, start: number, end: number): string[] {
  const lines: string[] = [];
  for (let line = start; line < end; line++) lines.push(prefix + text.line(line + 1).text);
  return lines;
}
