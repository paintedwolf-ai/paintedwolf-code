/**
 * Cut / Copy / Paste / Select all against editables and live selections.
 */

import { TAURI_PLATFORM } from "../../../shared/shell-vocabulary.generated.ts";
import { selectAll as cmSelectAll } from "@codemirror/commands";
import { EditorSelection, type EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import {
  copyToClipboard,
  readClipboardText,
  writeClipboardText,
} from "../../utils/clipboard.ts";
import { tauriPlatform } from "../runtime.ts";

const NON_TEXT_INPUT_TYPES = new Set([
  "button",
  "checkbox",
  "radio",
  "submit",
  "reset",
  "file",
  "image",
  "range",
  "color",
  "hidden",
]);

/** Input types that support selectionStart/selectionEnd and setSelectionRange per HTML spec. */
const SELECTION_INPUT_TYPES = new Set([
  "text",
  "search",
  "url",
  "tel",
  "password",
]);

function supportsTextSelection(
  el: HTMLInputElement | HTMLTextAreaElement,
): boolean {
  if (el instanceof HTMLTextAreaElement) return true;
  return SELECTION_INPUT_TYPES.has((el.type || "text").toLowerCase());
}

export type TextEditableElement =
  | HTMLInputElement
  | HTMLTextAreaElement
  | HTMLElement;

export type EditableSnapshot = {
  el: TextEditableElement;
  /** Character offsets for input / textarea and editor documents. */
  start: number;
  end: number;
  /** Cloned range for contenteditable (may be outside the element). */
  range: Range | null;
  readOnly: boolean;
  /** Surface kind captured at snapshot time so destroyed editors never fall through. */
  surface?: "input" | "codemirror" | "contenteditable";
  /** Document text captured at snapshot time for input/textarea and contenteditable. */
  docText?: string;
  /** Live CodeMirror view and immutable state captured at snapshot time. */
  cmView?: EditorView;
  cmState?: EditorState;
};

export type TextEditContext =
  | { kind: "editable"; snapshot: EditableSnapshot }
  | { kind: "selection"; text: string; target: EventTarget | null };

function isTextualInput(el: Element): el is HTMLInputElement {
  if (!(el instanceof HTMLInputElement)) return false;
  const type = (el.type || "text").toLowerCase();
  return !NON_TEXT_INPUT_TYPES.has(type);
}

/** Closest textual editable under the event target, or null. */
export function findTextEditable(target: EventTarget | null): TextEditableElement | null {
  if (!(target instanceof Element)) return null;
  const el = target.closest("input, textarea, [contenteditable]");
  if (!el) return null;
  if (el instanceof HTMLInputElement) {
    if (!isTextualInput(el) || el.disabled) return null;
    return el;
  }
  if (el instanceof HTMLTextAreaElement) {
    if (el.disabled) return null;
    return el;
  }
  if (el.getAttribute("contenteditable") === "false") return null;
  return el as HTMLElement;
}

function isReadOnly(el: TextEditableElement): boolean {
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) {
    return el.readOnly || el.disabled;
  }
  return el.getAttribute("contenteditable") === "false" || el.contentEditable === "false";
}

export function snapshotEditable(el: TextEditableElement): EditableSnapshot {
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) {
    const start = supportsTextSelection(el) ? (el.selectionStart ?? 0) : 0;
    const end = supportsTextSelection(el) ? (el.selectionEnd ?? 0) : 0;
    return {
      el,
      start,
      end,
      range: null,
      readOnly: isReadOnly(el),
      surface: "input",
      docText: el.value,
    };
  }
  // Editor state survives context-menu focus and synchronous select-all.
  if (el instanceof HTMLElement) {
    const view = EditorView.findFromDOM(el);
    if (view) {
      const main = view.state.selection.main;
      return {
        el,
        start: main.from,
        end: main.to,
        range: null,
        readOnly: isReadOnly(el) || view.state.readOnly,
        surface: "codemirror",
        cmView: view,
        cmState: view.state,
      };
    }
  }
  const sel = typeof window !== "undefined" ? window.getSelection() : null;
  let range: Range | null = null;
  if (sel && sel.rangeCount > 0) {
    const live = sel.getRangeAt(0);
    if (el.contains(live.commonAncestorContainer)) {
      range = live.cloneRange();
    }
  }
  return {
    el,
    start: 0,
    end: 0,
    range,
    readOnly: isReadOnly(el),
    surface: "contenteditable",
    docText: el.textContent ?? "",
  };
}

const SELECTABLE_USER_SELECT = new Set(["text", "all", "contain"]);

function computedUserSelect(el: Element): string {
  try {
    const style = window.getComputedStyle(el);
    return (style.userSelect || "").toLowerCase();
  } catch {
    return "";
  }
}

function startingElement(target: EventTarget | null): Element | null {
  if (target instanceof Element) return target;
  if (target instanceof Node) return target.parentElement;
  return null;
}

function rangeLivesIn(el: Element, range: Range): boolean {
  try {
    if (el.contains(range.commonAncestorContainer)) return true;
    return range.intersectsNode(el);
  } catch {
    return false;
  }
}

/** Selection text when the target is in the same selectable island as the live range. */
export function selectionCopyTextAtTarget(target: EventTarget | null): string | null {
  if (typeof window === "undefined") return null;
  if (!(target instanceof Node)) return null;
  const sel = window.getSelection();
  if (!sel || sel.isCollapsed || sel.rangeCount === 0) return null;
  const text = sel.toString();
  if (text.length === 0) return null;
  const range = sel.getRangeAt(0);

  let el: Element | null = startingElement(target);
  let sawNone = false;
  while (el && el !== document.body && el !== document.documentElement) {
    const mode = computedUserSelect(el);
    if (SELECTABLE_USER_SELECT.has(mode)) {
      return rangeLivesIn(el, range) ? text : null;
    }
    if (mode === "none") sawNone = true;
    el = el.parentElement;
  }

  if (sawNone) return null;
  try {
    if (!range.intersectsNode(target)) return null;
  } catch {
    return null;
  }
  return text;
}

/** Editable under the cursor, else a live selection in that selectable island. */
export function resolveTextEditContext(
  target: EventTarget | null,
): TextEditContext | null {
  const editable = findTextEditable(target);
  if (editable) {
    return { kind: "editable", snapshot: snapshotEditable(editable) };
  }
  const text = selectionCopyTextAtTarget(target);
  if (text !== null) {
    return { kind: "selection", text, target };
  }
  return null;
}

export function editableHasSelection(snap: EditableSnapshot): boolean {
  if (snap.el instanceof HTMLInputElement || snap.el instanceof HTMLTextAreaElement) {
    if (!supportsTextSelection(snap.el)) return false;
    return snap.end > snap.start;
  }
  if (snap.end > snap.start) return true;
  if (!snap.range) return false;
  return !snap.range.collapsed && snap.range.toString().length > 0;
}

export function selectedTextFromSnapshot(snap: EditableSnapshot): string {
  if (snap.el instanceof HTMLInputElement || snap.el instanceof HTMLTextAreaElement) {
    if (!supportsTextSelection(snap.el)) return "";
    return snap.el.value.slice(snap.start, snap.end);
  }
  if (snap.surface === "codemirror") {
    const view = EditorView.findFromDOM(snap.el);
    if (!view || (snap.cmView && view !== snap.cmView)) return "";
    return view.state.doc.sliceString(snap.start, snap.end);
  }
  if (snap.end > snap.start && snap.el instanceof HTMLElement) {
    const view = EditorView.findFromDOM(snap.el);
    if (view) {
      return view.state.doc.sliceString(snap.start, snap.end);
    }
  }
  return snap.range?.toString() ?? "";
}

function dispatchInput(el: HTMLElement, data: string | null, inputType: string): void {
  el.dispatchEvent(
    new InputEvent("input", {
      bubbles: true,
      cancelable: false,
      data,
      inputType,
    }),
  );
}

function dispatchBeforeInput(el: HTMLElement, data: string | null, inputType: string): boolean {
  return el.dispatchEvent(
    new InputEvent("beforeinput", {
      bubbles: true,
      cancelable: true,
      data,
      inputType,
    }),
  );
}

function replaceInputSelection(
  el: HTMLInputElement | HTMLTextAreaElement,
  start: number,
  end: number,
  insert: string,
  inputType: string,
): void {
  if (!supportsTextSelection(el)) return;
  const expectedValue = el.value;
  const data = insert.length > 0 ? insert : null;
  if (!dispatchBeforeInput(el, data, inputType)) return;
  if (!el.isConnected || isReadOnly(el) || !supportsTextSelection(el) || el.value !== expectedValue) return;
  el.focus();
  if (
    !el.isConnected ||
    isReadOnly(el) ||
    !supportsTextSelection(el) ||
    el.value !== expectedValue ||
    start < 0 ||
    end < start ||
    end > el.value.length
  ) {
    return;
  }
  const next = el.value.slice(0, start) + insert + el.value.slice(end);
  const caret = start + insert.length;
  el.value = next;
  try {
    el.setSelectionRange(caret, caret);
  } catch {
    // Some input types reject setSelectionRange.
  }
  dispatchInput(el, data, inputType);
}

function replaceContentEditableSelection(
  el: HTMLElement,
  range: Range | null,
  insert: string,
): void {
  const data = insert.length > 0 ? insert : null;
  const beforeInputType = insert.length === 0 ? "deleteByCut" : "insertFromPaste";
  if (!dispatchBeforeInput(el, data, beforeInputType)) return;
  el.focus();
  const sel = window.getSelection();
  if (!sel) return;
  sel.removeAllRanges();
  if (range) {
    sel.addRange(range);
  } else {
    const all = document.createRange();
    all.selectNodeContents(el);
    all.collapse(false);
    sel.addRange(all);
  }
  if (insert.length === 0) {
    if (typeof document.execCommand === "function") {
      document.execCommand("delete");
    } else if (sel.rangeCount > 0) {
      sel.getRangeAt(0).deleteContents();
    }
    dispatchInput(el, null, "deleteContent");
    return;
  }
  if (typeof document.execCommand === "function" && document.execCommand("insertText", false, insert)) {
    dispatchInput(el, insert, "insertText");
    return;
  }
  if (sel.rangeCount > 0) {
    const r = sel.getRangeAt(0);
    r.deleteContents();
    r.insertNode(document.createTextNode(insert));
    r.collapse(false);
  }
  dispatchInput(el, insert, "insertText");
}

function replaceCmSelection(
  view: EditorView,
  from: number,
  to: number,
  insert: string,
): void {
  view.dispatch({
    changes: { from, to, insert },
    selection: EditorSelection.cursor(from + insert.length),
  });
  view.focus();
}

type ValidatedEditableTarget =
  | { kind: "input"; el: HTMLInputElement | HTMLTextAreaElement; expectedValue: string }
  | { kind: "codemirror"; el: HTMLElement; view: EditorView; expectedState: EditorState }
  | { kind: "contenteditable"; el: HTMLElement; expectedDocText: string };

/**
 * Validates that a captured snapshot still points to a connected, writable
 * editable whose document and selection bounds have not diverged.
 */
function resolveWritableTarget(
  snap: EditableSnapshot,
  opts: {
    requireSelection: boolean;
    checkActiveSelection?: boolean;
    expectedValue?: string;
    expectedState?: EditorState;
    expectedDocText?: string;
  },
): ValidatedEditableTarget | null {
  if (snap.readOnly || !snap.el.isConnected || isReadOnly(snap.el)) return null;

  if (snap.el instanceof HTMLInputElement || snap.el instanceof HTMLTextAreaElement) {
    if (!isTextualInput(snap.el) && !(snap.el instanceof HTMLTextAreaElement)) return null;
    const expectedValue = opts.expectedValue ?? snap.docText ?? snap.el.value;
    if (snap.el.value !== expectedValue) return null;
    if (snap.start < 0 || snap.end < snap.start || snap.end > snap.el.value.length) return null;
    if (opts.requireSelection && snap.end <= snap.start) return null;
    if (
      opts.checkActiveSelection &&
      supportsTextSelection(snap.el) &&
      document.activeElement === snap.el &&
      (snap.el.selectionStart !== snap.start || snap.el.selectionEnd !== snap.end)
    ) {
      return null;
    }
    return { kind: "input", el: snap.el, expectedValue };
  }

  const liveView = EditorView.findFromDOM(snap.el);
  if (snap.surface === "codemirror" || snap.cmView || liveView) {
    if (!liveView || (snap.cmView && liveView !== snap.cmView)) return null;
    if (liveView.state.readOnly) return null;
    const expectedState = opts.expectedState ?? snap.cmState ?? liveView.state;
    // Checking EditorState identity catches doc edits, readOnly flips, explicit
    // reselection, and same-view owner rebinding even when text is equal, while
    // ordinary menu blur leaves EditorState unchanged.
    if (liveView.state !== expectedState) return null;
    if (snap.start < 0 || snap.end < snap.start || snap.end > liveView.state.doc.length) return null;
    if (opts.requireSelection && snap.end <= snap.start) return null;
    return { kind: "codemirror", el: snap.el, view: liveView, expectedState };
  }

  const currentDocText = snap.el.textContent ?? "";
  const expectedDocText = opts.expectedDocText ?? snap.docText ?? currentDocText;
  if (currentDocText !== expectedDocText) return null;
  if (snap.range) {
    if (!snap.el.contains(snap.range.commonAncestorContainer)) return null;
    if (opts.requireSelection && (snap.range.collapsed || snap.range.toString().length === 0)) return null;
  } else if (opts.requireSelection) {
    return null;
  }
  return { kind: "contenteditable", el: snap.el, expectedDocText };
}

export async function cutEditable(snap: EditableSnapshot): Promise<void> {
  if (!editableHasSelection(snap)) return;
  const pre = resolveWritableTarget(snap, { requireSelection: true });
  if (!pre) return;

  const text =
    pre.kind === "input"
      ? pre.el.value.slice(snap.start, snap.end)
      : pre.kind === "codemirror"
        ? pre.view.state.doc.sliceString(snap.start, snap.end)
        : (snap.range?.toString() ?? "");
  if (text.length === 0) return;

  try {
    await writeClipboardText(text);
  } catch {
    throw new Error("Could not write selection to clipboard.");
  }

  const post = resolveWritableTarget(snap, {
    requireSelection: true,
    checkActiveSelection: true,
    expectedValue: pre.kind === "input" ? pre.expectedValue : undefined,
    expectedState: pre.kind === "codemirror" ? pre.expectedState : undefined,
    expectedDocText: pre.kind === "contenteditable" ? pre.expectedDocText : undefined,
  });
  if (!post || post.kind !== pre.kind) return;

  if (post.kind === "input") {
    replaceInputSelection(post.el, snap.start, snap.end, "", "deleteByCut");
    return;
  }
  if (post.kind === "codemirror") {
    replaceCmSelection(post.view, snap.start, snap.end, "");
    return;
  }
  replaceContentEditableSelection(post.el, snap.range, "");
}

export async function copyEditable(snap: EditableSnapshot): Promise<void> {
  const text = selectedTextFromSnapshot(snap);
  if (text.length === 0) return;
  await copyToClipboard(text);
}

type NativePasteGuard = {
  token: number;
  cancel: () => void;
};

type PendingKeyboardPaste = {
  target: Node;
  expiresAt: number;
};

const NATIVE_PASTE_GUARD_TIMEOUT_MS = 1_000;
const KEYBOARD_PASTE_WINDOW_MS = 250;

let nativePasteSeq = 0;
let activeNativePaste: NativePasteGuard | null = null;

function isEditableFocused(snap: EditableSnapshot): boolean {
  const active = document.activeElement;
  if (!active) return false;
  if (snap.el instanceof HTMLInputElement || snap.el instanceof HTMLTextAreaElement) {
    return active === snap.el;
  }
  return active === snap.el || snap.el.contains(active);
}

function isFocusedEditableTarget(snap: EditableSnapshot, target: EventTarget | null): boolean {
  if (!(target instanceof Node) || !isEditableFocused(snap)) return false;
  if (snap.el instanceof HTMLInputElement || snap.el instanceof HTMLTextAreaElement) {
    return target === snap.el;
  }
  return target === snap.el || snap.el.contains(target);
}

function isPasteShortcut(event: KeyboardEvent): boolean {
  const key = event.key.toLowerCase();
  if ((key === "v" || event.code === "KeyV") && (event.metaKey || (event.ctrlKey && !event.altKey))) {
    return true;
  }
  if (event.key === "Insert" && event.shiftKey && !event.ctrlKey && !event.metaKey && !event.altKey) {
    return true;
  }
  return false;
}

function isSameEditableTarget(a: Node | null, b: EventTarget | null): boolean {
  if (!a || !(b instanceof Node)) return false;
  if (a === b || a.contains(b) || b.contains(a)) return true;
  const aEditable = findTextEditable(a instanceof Element ? a : a.parentElement);
  const bEditable = findTextEditable(b instanceof Element ? b : b.parentElement);
  return aEditable !== null && aEditable === bEditable;
}

export async function pasteEditable(snap: EditableSnapshot): Promise<void> {
  const pre = resolveWritableTarget(snap, { requireSelection: false });
  if (!pre) return;

  if (tauriPlatform() === TAURI_PLATFORM.MACOS || tauriPlatform() === TAURI_PLATFORM.LINUX) {
    // Native paste reads the clipboard on the person's behalf and fires
    // a real paste event, so images and rich text reach the editor's handler.
    activeNativePaste?.cancel();
    const token = ++nativePasteSeq;
    restoreEditableSelection(snap);
    if (!isEditableFocused(snap)) return;

    // CodeMirror selection restoration dispatches a transaction and creates a
    // new EditorState, so capture the expected state after focus is restored.
    let expectedState: EditorState | undefined;
    if (pre.kind === "codemirror") {
      const liveView = EditorView.findFromDOM(snap.el);
      if (
        !liveView ||
        liveView !== pre.view ||
        liveView.state.readOnly ||
        !liveView.state.doc.eq(pre.expectedState.doc)
      ) {
        return;
      }
      expectedState = liveView.state;
    }

    const { invoke } = await import("@tauri-apps/api/core");
    if (token !== nativePasteSeq || !isEditableFocused(snap)) return;
    const expected = {
      requireSelection: false,
      checkActiveSelection: true,
      expectedValue: pre.kind === "input" ? pre.expectedValue : undefined,
      expectedState,
      expectedDocText: pre.kind === "contenteditable" ? pre.expectedDocText : undefined,
    };
    const live = resolveWritableTarget(snap, expected);
    if (!live || live.kind !== pre.kind) return;

    let settled = false;
    let pendingKeyboardPaste: PendingKeyboardPaste | null = null;
    let guardTimer: ReturnType<typeof setTimeout> | null = null;
    const onKeyDown = (event: KeyboardEvent) => {
      if (!isPasteShortcut(event)) return;
      const target =
        event.target instanceof Node
          ? event.target
          : document.activeElement;
      if (!target) return;
      pendingKeyboardPaste = {
        target,
        expiresAt: Date.now() + KEYBOARD_PASTE_WINDOW_MS,
      };
    };
    const onNativePaste = (event: Event) => {
      if (
        pendingKeyboardPaste &&
        Date.now() <= pendingKeyboardPaste.expiresAt &&
        isSameEditableTarget(pendingKeyboardPaste.target, event.target)
      ) {
        pendingKeyboardPaste = null;
        return;
      }
      if (settled || token !== nativePasteSeq) {
        event.preventDefault();
        event.stopImmediatePropagation();
        return;
      }
      if (
        !isFocusedEditableTarget(snap, event.target) ||
        resolveWritableTarget(snap, expected) === null
      ) {
        event.preventDefault();
        event.stopImmediatePropagation();
        return;
      }
      settled = true;
    };
    const cleanup = () => {
      if (guardTimer !== null) {
        clearTimeout(guardTimer);
        guardTimer = null;
      }
      document.removeEventListener("keydown", onKeyDown, true);
      document.removeEventListener("paste", onNativePaste, true);
      if (activeNativePaste?.token === token) {
        activeNativePaste = null;
      }
    };
    guardTimer = setTimeout(cleanup, NATIVE_PASTE_GUARD_TIMEOUT_MS);
    activeNativePaste = {
      token,
      cancel: () => {
        settled = true;
        cleanup();
      },
    };
    document.addEventListener("keydown", onKeyDown, true);
    document.addEventListener("paste", onNativePaste, true);
    try {
      await invoke("paste_into_focused_view");
    } finally {
      cleanup();
    }
    return;
  }

  const read = await readClipboardText();
  // A clipboard we could not read has nothing to paste.
  if (!read.readable || read.text.length === 0) return;

  const post = resolveWritableTarget(snap, {
    requireSelection: false,
    checkActiveSelection: true,
    expectedValue: pre.kind === "input" ? pre.expectedValue : undefined,
    expectedState: pre.kind === "codemirror" ? pre.expectedState : undefined,
    expectedDocText: pre.kind === "contenteditable" ? pre.expectedDocText : undefined,
  });
  if (!post || post.kind !== pre.kind) return;

  const text = read.text;
  if (post.kind === "input") {
    if (!supportsTextSelection(post.el)) return;
    replaceInputSelection(post.el, snap.start, snap.end, text, "insertFromPaste");
    return;
  }
  if (post.kind === "codemirror") {
    replaceCmSelection(post.view, snap.start, snap.end, text);
    return;
  }
  replaceContentEditableSelection(post.el, snap.range, text);
}

/** Puts focus and the captured selection back before a system edit action. */
export function restoreEditableSelection(snap: EditableSnapshot): void {
  const el = snap.el;
  if (!el.isConnected) return;
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) {
    el.focus();
    if (supportsTextSelection(el)) {
      try {
        el.setSelectionRange(snap.start, snap.end);
      } catch {
        // Some input types reject setSelectionRange.
      }
    }
    return;
  }
  if (snap.surface === "codemirror" || snap.cmView) {
    const view = EditorView.findFromDOM(el);
    if (!view || (snap.cmView && view !== snap.cmView)) return;
    if (snap.start < 0 || snap.end < snap.start || snap.end > view.state.doc.length) return;
    view.dispatch({ selection: EditorSelection.range(snap.start, snap.end) });
    view.focus();
    return;
  }
  const view = EditorView.findFromDOM(el);
  if (view) {
    if (snap.start < 0 || snap.end < snap.start || snap.end > view.state.doc.length) return;
    view.dispatch({ selection: EditorSelection.range(snap.start, snap.end) });
    view.focus();
    return;
  }
  el.focus();
  const sel = window.getSelection();
  if (sel && snap.range && el.contains(snap.range.commonAncestorContainer)) {
    sel.removeAllRanges();
    sel.addRange(snap.range);
  }
}

export function selectAllEditable(snap: EditableSnapshot): void {
  const el = snap.el;
  // Editor state controls selection for custom editor surfaces.
  if (el instanceof HTMLElement) {
    const view = EditorView.findFromDOM(el);
    if (view) {
      cmSelectAll(view);
      view.focus();
      return;
    }
  }
  el.focus();
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) {
    try {
      el.select();
    } catch {
      if (supportsTextSelection(el)) {
        el.setSelectionRange(0, el.value.length);
      }
    }
    return;
  }
  const range = document.createRange();
  range.selectNodeContents(el);
  const sel = window.getSelection();
  sel?.removeAllRanges();
  sel?.addRange(range);
}

export async function copySelectionText(text: string): Promise<void> {
  if (text.length === 0) return;
  await copyToClipboard(text);
}

/**
 * Expand the selection to the largest contiguous selectable ancestor under
 * the contextmenu target (stops at chrome `user-select: none`).
 */
export function selectAllAroundTarget(target: EventTarget | null): void {
  if (typeof window === "undefined") return;
  if (!(target instanceof Node)) return;
  let el: Element | null =
    target instanceof Element ? target : target.parentElement;
  let best: Element | null = null;
  while (el && el !== document.body && el !== document.documentElement) {
    try {
      if (window.getComputedStyle(el).userSelect === "none") break;
      best = el;
    } catch {
      break;
    }
    el = el.parentElement;
  }
  if (!best) return;
  const range = document.createRange();
  range.selectNodeContents(best);
  const sel = window.getSelection();
  sel?.removeAllRanges();
  sel?.addRange(range);
}
