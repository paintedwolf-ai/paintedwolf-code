import type { SelectionRange, Text } from "@codemirror/state";

/** 1-based inclusive lines a selection covers. An end at a line's start leaves that line out; a caret covers its own. */
export function selectionLines(doc: Text, range: SelectionRange): { first: number; last: number } {
  return {
    first: doc.lineAt(range.from).number,
    last: doc.lineAt(range.empty ? range.to : range.to - 1).number,
  };
}
