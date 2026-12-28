import { describe, expect, it } from "vitest";
import { EditorSelection, EditorState, type StateCommand } from "@codemirror/state";
import {
  skipAndSelectNextOccurrence,
  toLowerCase,
  toUpperCase,
} from "./editor-commands.ts";

function run(
  command: StateCommand,
  doc: string,
  selection: EditorSelection,
): EditorState {
  let state = EditorState.create({
    doc,
    selection,
    extensions: EditorState.allowMultipleSelections.of(true),
  });
  expect(command({
    state,
    dispatch: (transaction) => {
      state = transaction.state;
    },
  })).toBe(true);
  return state;
}

describe("skipAndSelectNextOccurrence", () => {
  it("wraps from the final occurrence to the first", () => {
    const state = run(
      skipAndSelectNextOccurrence,
      "one x one x one",
      EditorSelection.single(12, 15),
    );
    expect(state.selection.main.from).toBe(0);
    expect(state.selection.main.to).toBe(3);
  });

  it("expands an empty selection and skips its current word", () => {
    const state = run(
      skipAndSelectNextOccurrence,
      "one x one",
      EditorSelection.single(1),
    );
    expect(state.selection.main.from).toBe(6);
    expect(state.selection.main.to).toBe(9);
  });
});

describe("case conversion selections", () => {
  it("selects the full replacement when uppercase changes UTF-16 length", () => {
    const state = run(
      toUpperCase,
      "straße",
      EditorSelection.single(0, 6),
    );
    expect(state.doc.toString()).toBe("STRASSE");
    expect(state.selection.main.from).toBe(0);
    expect(state.selection.main.to).toBe(7);
  });

  it("maps later multi-selections across earlier length changes", () => {
    const state = run(
      toUpperCase,
      "ß x ß",
      EditorSelection.create([
        EditorSelection.range(0, 1),
        EditorSelection.range(4, 5),
      ], 1),
    );
    expect(state.doc.toString()).toBe("SS x SS");
    expect(state.selection.ranges.map(({ from, to }) => [from, to])).toEqual([
      [0, 2],
      [5, 7],
    ]);
  });

  it("maps lowercase expansions", () => {
    const state = run(
      toLowerCase,
      "İ",
      EditorSelection.single(0, 1),
    );
    expect(state.doc.toString()).toBe("i̇");
    expect(state.selection.main.to).toBe(2);
  });

  it("maps multiple empty carets, backward direction, and mainIndex across expanding edits", () => {
    // "ß" at [0,1] -> "SS" (+1), empty caret at 2 (between spaces),
    // "ß" at [5,6] -> "SS" (+2), empty caret at 7 (between spaces).
    const initial = EditorSelection.create(
      [
        EditorSelection.range(1, 0),
        EditorSelection.cursor(2),
        EditorSelection.range(5, 6),
        EditorSelection.cursor(7),
      ],
      1,
    );
    const state = run(toUpperCase, "ß   aß   b", initial);
    expect(state.doc.toString()).toBe("SS   aSS   b");
    expect(state.selection.mainIndex).toBe(1);
    expect(
      state.selection.ranges.map((r) => ({ anchor: r.anchor, head: r.head })),
    ).toEqual([
      { anchor: 2, head: 0 },
      { anchor: 3, head: 3 },
      { anchor: 6, head: 8 },
      { anchor: 9, head: 9 },
    ]);

    // Subsequent insertion at the mapped empty carets lands at the shifted offsets.
    const afterInsert = state.update(
      state.changeByRange((range) => {
        if (!range.empty) return { range };
        return {
          changes: { from: range.head, insert: "X" },
          range: EditorSelection.cursor(range.head + 1),
        };
      }),
    ).state;
    expect(afterInsert.doc.toString()).toBe("SS X  aSS X  b");
  });
});
