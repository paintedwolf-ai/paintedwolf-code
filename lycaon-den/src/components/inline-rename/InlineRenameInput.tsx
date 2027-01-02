import { createSignal, onSettled, untrack } from "solid-js";
import { isImeComposition } from "../../platform/interaction/ime-composition.ts";

/**
 * Enforces a Unicode code-point limit like native maxlength:
 * trims only the newly inserted slice around the caret, preserves the tail,
 * keeps the caret behind the kept inserted text, and lets an already-overlong
 * name be shortened step by step.
 */
function clampInsertedCodePoints(
  prev: string,
  next: string,
  cursorUTF16: number | null,
  maxCodePoints: number,
): { value: string; cursor: number } {
  const safeCursor = cursorUTF16 === null ? next.length : Math.max(0, Math.min(cursorUTF16, next.length));
  if (maxCodePoints <= 0) {
    return { value: "", cursor: 0 };
  }
  const nextCP = Array.from(next);
  if (nextCP.length <= maxCodePoints) {
    return { value: next, cursor: safeCursor };
  }
  const prevCP = Array.from(prev);
  if (prevCP.length > maxCodePoints && nextCP.length <= prevCP.length) {
    return { value: next, cursor: safeCursor };
  }
  const cursorCP = Array.from(next.slice(0, safeCursor)).length;
  let suffixLen = 0;
  const maxSuffix = Math.min(nextCP.length - cursorCP, prevCP.length);
  while (
    suffixLen < maxSuffix &&
    prevCP[prevCP.length - 1 - suffixLen] === nextCP[nextCP.length - 1 - suffixLen]
  ) {
    suffixLen += 1;
  }
  let prefixLen = 0;
  const maxPrefix = Math.min(cursorCP, prevCP.length - suffixLen);
  while (prefixLen < maxPrefix && prevCP[prefixLen] === nextCP[prefixLen]) {
    prefixLen += 1;
  }
  const allowedInsert = Math.max(0, maxCodePoints - (prefixLen + suffixLen));
  const inserted = nextCP.slice(prefixLen, nextCP.length - suffixLen);
  const keptInsert = inserted.slice(0, allowedInsert);
  const head = nextCP.slice(0, prefixLen).concat(keptInsert).join("");
  const tail = suffixLen > 0 ? nextCP.slice(nextCP.length - suffixLen).join("") : "";
  return { value: head + tail, cursor: head.length };
}

export type InlineRenameInputProps = {
  initialValue: string;
  class?: string;
  testId?: string;
  maxLength?: number;
  ariaLabel?: string;
  disabled?: boolean;
  spellcheck?: boolean;
  autocomplete?: string;
  /** Select a useful portion of the initial value rather than the whole name. */
  selectionRange?: (value: string) => { start: number; end: number };
  /** Whether blur commits the current draft; false cancels instead. */
  shouldCommitOnBlur?: (value: string) => boolean;
  onCommit: (next: string) => void | Promise<boolean>;
  onCancel: () => void;
};

/**
 * Shared inline rename field: Enter/blur commit, Esc cancel.
 * Empty or unchanged drafts cancel without calling onCommit.
 */
export function InlineRenameInput(props: InlineRenameInputProps) {
  const initialValue = untrack(() => props.initialValue);
  let currentDraft = initialValue;
  const [draft, setDraft] = createSignal(initialValue);
  // The value the draft was seeded from. The name can change under the open editor
  // (an auto-title over SSE); an untouched draft must not commit over it.
  const seeded = initialValue.trim();
  let settled = false;
  let composing = false;
  let preCompositionDraft = initialValue;
  let field!: HTMLInputElement;

  const applyBoundedDraft = (input: HTMLInputElement, prev: string, raw: string) => {
    if (props.maxLength === undefined) {
      currentDraft = raw;
      setDraft(currentDraft);
      return;
    }
    const clamped = clampInsertedCodePoints(prev, raw, input.selectionStart, props.maxLength);
    if (clamped.value !== raw) {
      input.value = clamped.value;
      input.setSelectionRange(clamped.cursor, clamped.cursor);
    }
    currentDraft = clamped.value;
    setDraft(currentDraft);
  };

  // `autofocus` applies only to markup present at page load, so a field mounted
  // later focuses itself. Selecting the text makes replacing the name one keystroke.
  onSettled(() => {
    field.focus();
    const range = untrack(() => props.selectionRange?.(initialValue));
    if (range) {
      field.setSelectionRange(range.start, range.end);
    } else {
      field.select();
    }
  });

  const finish = (mode: "commit" | "cancel") => {
    if (settled) return;
    settled = true;
    if (mode === "cancel") {
      props.onCancel();
      return;
    }
    const next = currentDraft.trim();
    if (!next || next === seeded || next === props.initialValue.trim()) {
      props.onCancel();
      return;
    }
    if (props.maxLength !== undefined && Array.from(next).length > props.maxLength) {
      // Still an overlong name being shortened: the host would refuse it, so the field stays open.
      settled = false;
      return;
    }
    const result = props.onCommit(next);
    if (result) void result.then(accepted => { if (!accepted) settled = false; }, () => { settled = false; });
  };

  return (
    <input
      ref={field}
      class={props.class}
      data-testid={props.testId}
      value={draft()}
      aria-label={props.ariaLabel ?? "Rename"}
      disabled={props.disabled}
      spellcheck={props.spellcheck}
      autocomplete={props.autocomplete}
      onCompositionStart={() => {
        composing = true;
        preCompositionDraft = currentDraft;
      }}
      onCompositionEnd={(e) => {
        composing = false;
        applyBoundedDraft(e.currentTarget, preCompositionDraft, e.currentTarget.value);
      }}
      onInput={(e) => {
        const raw = e.currentTarget.value;
        if (composing || isImeComposition(e)) {
          currentDraft = raw;
          setDraft(currentDraft);
          return;
        }
        applyBoundedDraft(e.currentTarget, currentDraft, raw);
      }}
      onBlur={() =>
        finish(props.shouldCommitOnBlur?.(currentDraft) === false ? "cancel" : "commit")
      }
      onKeyDown={(e) => {
        if (isImeComposition(e)) return;
        if (e.key === "Enter") {
          e.preventDefault();
          finish("commit");
        }
        if (e.key === "Escape") {
          e.preventDefault();
          e.stopPropagation();
          finish("cancel");
        }
      }}
    />
  );
}
