/** Save-time whitespace and line-ending hygiene from EditorConfig properties. */

import type { ChangeSpec, Text } from "@codemirror/state";
import type { EditorConfigProps } from "./editorconfig.ts";
import type { EolKind } from "./eol.ts";

/** The exact edits save hygiene makes and the line ending it selects. */
export type SaveHygieneChanges = {
  /** Each trimmed run and the final newline on their own, never a whole-document replacement. */
  changes: ChangeSpec[];
  eol: EolKind;
};

const TRAILING_WHITESPACE = /[ \t]+$/u;

/** Hygiene as the smallest edits that produce it, so every other character keeps its author. */
export function saveHygieneChanges(doc: Text, eol: EolKind, props: EditorConfigProps | undefined): SaveHygieneChanges {
  const changes: ChangeSpec[] = [];
  const trim = props?.trimTrailingWhitespace === true;
  const stripFinalNewline = props?.insertFinalNewline === false;

  // When stripping final newlines, compute the post-trim terminal cut first so
  // whitespace-only trailing lines are removed in one pass with disjoint edits.
  let retainedLines = doc.lines;
  let terminalCutFrom = doc.length;
  if (stripFinalNewline) {
    while (retainedLines > 0) {
      const line = doc.line(retainedLines);
      const effectiveText = trim ? line.text.replace(TRAILING_WHITESPACE, "") : line.text;
      if (effectiveText.length > 0) break;
      retainedLines--;
    }
    if (retainedLines === 0) {
      terminalCutFrom = 0;
    } else if (retainedLines < doc.lines) {
      terminalCutFrom = doc.line(retainedLines).to;
    }
  }

  if (trim) {
    for (let number = 1; number <= retainedLines; number++) {
      const line = doc.line(number);
      const match = TRAILING_WHITESPACE.exec(line.text);
      if (match) changes.push({ from: line.from + match.index, to: line.to });
    }
  }

  if (props?.insertFinalNewline === true) {
    // Empty files remain empty, and a trailing whitespace-only line already ends
    // with a newline once trimmed.
    const lastLine = doc.line(doc.lines);
    const postTrimLastLine = trim
      ? lastLine.text.replace(TRAILING_WHITESPACE, "")
      : lastLine.text;
    if (doc.length > 0 && postTrimLastLine.length > 0) {
      changes.push({ from: doc.length, insert: "\n" });
    }
  } else if (stripFinalNewline && terminalCutFrom < doc.length) {
    changes.push({ from: terminalCutFrom, to: doc.length });
  }
  return { changes, eol: props?.endOfLine ?? eol };
}
