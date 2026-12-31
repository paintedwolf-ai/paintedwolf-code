import {
  EditorSelection,
  type ChangeSpec,
  type EditorState,
  type StateCommand,
  type Transaction,
  type TransactionSpec,
} from "@codemirror/state";
import { copyLineDown } from "@codemirror/commands";
import {
  SearchCursor,
  selectNextOccurrence,
  selectSelectionMatches,
} from "@codemirror/search";
import { undoSelectionHistory } from "./selection-history.ts";

function apply(
  state: EditorState,
  dispatch: (tr: Transaction) => void,
  spec: TransactionSpec,
): void {
  dispatch(state.update(spec));
}

export const EDITOR_SELECTION_COMMAND_IDS = [
  "editor.addCursorAbove",
  "editor.addCursorBelow",
  "editor.splitSelectionIntoLines",
  "editor.selectNextOccurrence",
  "editor.skipAndSelectNextOccurrence",
  "editor.selectAllOccurrences",
  "editor.undoSelection",
] as const;

export const EDITOR_MUTATION_COMMAND_IDS = [
  "editor.joinLines",
  "editor.sortSelectedLines",
  "editor.duplicateSelection",
  "editor.toUpperCase",
  "editor.toLowerCase",
] as const;

type EditorEditingCommandId =
  | (typeof EDITOR_SELECTION_COMMAND_IDS)[number]
  | (typeof EDITOR_MUTATION_COMMAND_IDS)[number];

const EDITOR_MUTATING_COMMAND_SET: ReadonlySet<EditorEditingCommandId> = new Set(
  EDITOR_MUTATION_COMMAND_IDS,
);

export function editorCommandMutatesDocument(id: EditorEditingCommandId): boolean {
  return EDITOR_MUTATING_COMMAND_SET.has(id);
}

function goalColumnFor(state: import("@codemirror/state").EditorState): number {
  const main = state.selection.main;
  if (main.goalColumn != null) return main.goalColumn;
  const line = state.doc.lineAt(main.head);
  return main.head - line.from;
}

function addCursorVertical(forward: boolean): StateCommand {
  return ({ state, dispatch }) => {
    const main = state.selection.main;
    const line = state.doc.lineAt(main.head);
    if (forward) {
      if (line.number >= state.doc.lines) return false;
    } else if (line.number <= 1) {
      return false;
    }
    const goal = goalColumnFor(state);
    const nextLine = state.doc.line(line.number + (forward ? 1 : -1));
    const col = Math.min(goal, nextLine.length);
    const cursor = EditorSelection.cursor(
      nextLine.from + col,
      undefined,
      undefined,
      goal,
    );
    const ranges = [...state.selection.ranges, cursor];
    apply(state, dispatch, {
      selection: EditorSelection.create(ranges, ranges.length - 1),
      userEvent: "select",
    });
    return true;
  };
}

export const addCursorAbove = addCursorVertical(false);
export const addCursorBelow = addCursorVertical(true);

export const splitSelectionIntoLines: StateCommand = ({ state, dispatch }) => {
  const next: import("@codemirror/state").SelectionRange[] = [];
  let changed = false;
  for (const range of state.selection.ranges) {
    if (range.empty) {
      next.push(range);
      continue;
    }
    const fromLine = state.doc.lineAt(range.from);
    const toPos = range.to > range.from ? range.to - 1 : range.to;
    const toLine = state.doc.lineAt(toPos);
    if (toLine.number - fromLine.number < 1) {
      next.push(range);
      continue;
    }
    changed = true;
    for (let n = fromLine.number; n <= toLine.number; n++) {
      const line = state.doc.line(n);
      next.push(EditorSelection.cursor(line.to));
    }
  }
  if (!changed) return false;
  apply(state, dispatch, {
    selection: EditorSelection.create(next, next.length - 1),
    userEvent: "select",
  });
  return true;
};

export const skipAndSelectNextOccurrence: StateCommand = (target) => {
  const { state, dispatch } = target;
  let main = state.selection.main;
  if (main.empty) {
    const word = state.wordAt(main.head);
    if (!word) return false;
    main = word;
  }
  const query = state.doc.sliceString(main.from, main.to);
  if (!query) return false;
  const others = state.selection.ranges.filter(
    (_, i) => i !== state.selection.mainIndex,
  );
  let nextRange: import("@codemirror/state").SelectionRange | null = null;
  for (const cursor of [
    new SearchCursor(state.doc, query, main.to, state.doc.length),
    new SearchCursor(state.doc, query, 0, main.from),
  ]) {
    for (let match = cursor.next(); !match.done; match = cursor.next()) {
      const candidate = EditorSelection.range(match.value.from, match.value.to);
      if (!others.some((range) =>
        range.from === candidate.from && range.to === candidate.to
      )) {
        nextRange = candidate;
        break;
      }
    }
    if (nextRange) break;
  }
  if (!nextRange) {
    if (others.length === 0) return false;
    apply(state, dispatch, {
      selection: EditorSelection.create(others, Math.min(others.length - 1, 0)),
      userEvent: "select",
    });
    return true;
  }
  const ranges = [...others, nextRange];
  apply(state, dispatch, {
    selection: EditorSelection.create(ranges, ranges.length - 1),
    userEvent: "select",
  });
  return true;
};

export const selectAllOccurrences: StateCommand = selectSelectionMatches;

export const undoSelection: StateCommand = undoSelectionHistory;

export const joinLines: StateCommand = ({ state, dispatch }) => {
  if (state.readOnly) return false;
  type JoinGroup = {
    startNum: number;
    endNum: number;
    joinAt: number;
    selectionIndex: number;
  };
  const groups: JoinGroup[] = [];
  const rangeGroup: Array<JoinGroup | null> = [];

  for (const range of state.selection.ranges) {
    const startLine = state.doc.lineAt(range.from);
    let endLine = state.doc.lineAt(
      range.empty ? range.head : Math.max(range.from, range.to - 1),
    );
    if (range.empty || endLine.number === startLine.number) {
      if (startLine.number >= state.doc.lines) {
        rangeGroup.push(null);
        continue;
      }
      endLine = state.doc.line(startLine.number + 1);
    }
    const last = groups[groups.length - 1];
    if (last && startLine.number <= last.endNum) {
      last.endNum = Math.max(last.endNum, endLine.number);
      rangeGroup.push(last);
    } else {
      const group: JoinGroup = {
        startNum: startLine.number,
        endNum: endLine.number,
        joinAt: 0,
        selectionIndex: -1,
      };
      groups.push(group);
      rangeGroup.push(group);
    }
  }

  if (groups.length === 0) return false;

  const changes: ChangeSpec[] = [];
  let docOffset = 0;
  for (const group of groups) {
    const startLine = state.doc.line(group.startNum);
    const endLine = state.doc.line(group.endNum);
    const from = startLine.from;
    const to = endLine.to;
    const firstText = startLine.text.replace(/[ \t]+$/u, "");
    const tailParts: string[] = [];
    for (let n = group.startNum + 1; n <= group.endNum; n++) {
      const trimmed = state.doc.line(n).text.trim();
      if (trimmed.length > 0) tailParts.push(trimmed);
    }
    let joined: string;
    if (firstText.length > 0 && tailParts.length > 0) {
      joined = `${firstText} ${tailParts.join(" ")}`;
      group.joinAt = from + docOffset + firstText.length + 1;
    } else if (firstText.length > 0) {
      joined = firstText;
      group.joinAt = from + docOffset + firstText.length;
    } else {
      joined = tailParts.join(" ");
      group.joinAt = from + docOffset;
    }
    changes.push({ from, to, insert: joined });
    docOffset += joined.length - (to - from);
  }

  const changeSet = state.changes(changes);
  const selections: import("@codemirror/state").SelectionRange[] = [];
  let nextMainIndex = 0;
  for (let i = 0; i < state.selection.ranges.length; i++) {
    const group = rangeGroup[i];
    if (group) {
      if (group.selectionIndex === -1) {
        group.selectionIndex = selections.length;
        selections.push(EditorSelection.cursor(group.joinAt));
      }
      if (i === state.selection.mainIndex) {
        nextMainIndex = group.selectionIndex;
      }
    } else {
      const mapped = changeSet.mapPos(state.selection.ranges[i]!.head, 1);
      if (i === state.selection.mainIndex) {
        nextMainIndex = selections.length;
      }
      selections.push(EditorSelection.cursor(mapped));
    }
  }

  apply(state, dispatch, {
    changes: changeSet,
    selection: EditorSelection.create(selections, nextMainIndex),
    userEvent: "input",
  });
  return true;
};

export const sortSelectedLines: StateCommand = ({ state, dispatch }) => {
  if (state.readOnly) return false;
  const changes: ChangeSpec[] = [];
  let any = false;
  for (const range of state.selection.ranges) {
    if (range.empty) continue;
    const fromLine = state.doc.lineAt(range.from);
    const toLine = state.doc.lineAt(Math.max(range.from, range.to - 1));
    if (toLine.number - fromLine.number < 1) continue;
    const lines: string[] = [];
    for (let n = fromLine.number; n <= toLine.number; n++) {
      lines.push(state.doc.line(n).text);
    }
    const sorted = lines.slice().sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
    if (sorted.every((l, i) => l === lines[i])) continue;
    const insert = sorted.join(state.lineBreak);
    changes.push({ from: fromLine.from, to: toLine.to, insert });
    any = true;
  }
  if (!any) return false;
  apply(state, dispatch, { changes, userEvent: "input" });
  return true;
};

export const duplicateSelection: StateCommand = (target) => {
  const { state, dispatch } = target;
  if (state.readOnly) return false;
  const ranges = state.selection.ranges;
  if (ranges.every((r) => r.empty)) {
    return copyLineDown(target);
  }
  const changes: ChangeSpec[] = [];
  const nextRanges: import("@codemirror/state").SelectionRange[] = [];
  let offset = 0;
  for (const range of ranges) {
    if (range.empty) {
      nextRanges.push(
        EditorSelection.cursor(range.head + offset),
      );
      continue;
    }
    const text = state.doc.sliceString(range.from, range.to);
    const insertAt = range.to + offset;
    changes.push({ from: range.to, to: range.to, insert: text });
    nextRanges.push(
      EditorSelection.range(insertAt, insertAt + text.length),
    );
    offset += text.length;
  }
  if (changes.length === 0) return false;
  apply(state, dispatch, {
    changes,
    selection: EditorSelection.create(nextRanges, nextRanges.length - 1),
    userEvent: "input",
  });
  return true;
};

function wordAround(
  state: import("@codemirror/state").EditorState,
  pos: number,
): { from: number; to: number } | null {
  const line = state.doc.lineAt(pos);
  const text = line.text;
  const offset = pos - line.from;
  // Scan both sides so a caret after a word still selects that word.
  let start = offset;
  let end = offset;
  while (start > 0 && /\w/.test(text[start - 1]!)) start--;
  while (end < text.length && /\w/.test(text[end]!)) end++;
  if (start === end) return null;
  return { from: line.from + start, to: line.from + end };
}

function mapCase(upper: boolean): StateCommand {
  return ({ state, dispatch }) => {
    if (state.readOnly) return false;
    type CaseTarget = {
      from: number;
      to: number;
      mappedFrom: number;
      mappedTo: number;
      selectionIndex: number;
    };
    const targets: CaseTarget[] = [];
    const expanded: Array<{ from: number; to: number; refIndex: number }> = [];
    const rangeRefs: Array<
      | { kind: "cursor"; pos: number }
      | { kind: "target"; target: CaseTarget; reversed: boolean }
    > = [];
    for (const range of state.selection.ranges) {
      let from = range.from;
      let to = range.to;
      if (range.empty) {
        const word = wordAround(state, range.head);
        if (!word) {
          rangeRefs.push({ kind: "cursor", pos: range.head });
          continue;
        }
        from = word.from;
        to = word.to;
      }
      const refIndex = rangeRefs.length;
      rangeRefs.push({
        kind: "target",
        target: null as unknown as CaseTarget,
        reversed: range.anchor > range.head,
      });
      expanded.push({ from, to, refIndex });
    }
    expanded.sort((a, b) => a.from - b.from || a.to - b.to);
    for (const item of expanded) {
      const last = targets[targets.length - 1];
      let target: CaseTarget;
      if (last && item.from <= last.to) {
        last.to = Math.max(last.to, item.to);
        target = last;
      } else {
        target = {
          from: item.from,
          to: item.to,
          mappedFrom: 0,
          mappedTo: 0,
          selectionIndex: -1,
        };
        targets.push(target);
      }
      const ref = rangeRefs[item.refIndex];
      if (ref && ref.kind === "target") {
        ref.target = target;
      }
    }

    const changes: ChangeSpec[] = [];
    let any = false;
    let offset = 0;
    for (const target of targets) {
      const text = state.doc.sliceString(target.from, target.to);
      const mapped = upper ? text.toUpperCase() : text.toLowerCase();
      target.mappedFrom = target.from + offset;
      target.mappedTo = target.mappedFrom + mapped.length;
      if (mapped !== text) {
        changes.push({ from: target.from, to: target.to, insert: mapped });
        offset += mapped.length - (target.to - target.from);
        any = true;
      }
    }
    if (!any) return false;

    const changeSet = state.changes(changes);
    const nextRanges: import("@codemirror/state").SelectionRange[] = [];
    let nextMainIndex = 0;
    for (let i = 0; i < rangeRefs.length; i++) {
      const ref = rangeRefs[i]!;
      if (ref.kind === "cursor") {
        if (i === state.selection.mainIndex) nextMainIndex = nextRanges.length;
        nextRanges.push(EditorSelection.cursor(changeSet.mapPos(ref.pos, 1)));
      } else {
        if (ref.target.selectionIndex === -1) {
          ref.target.selectionIndex = nextRanges.length;
          nextRanges.push(
            ref.reversed
              ? EditorSelection.range(ref.target.mappedTo, ref.target.mappedFrom)
              : EditorSelection.range(ref.target.mappedFrom, ref.target.mappedTo),
          );
        }
        if (i === state.selection.mainIndex) {
          nextMainIndex = ref.target.selectionIndex;
        }
      }
    }
    apply(state, dispatch, {
      changes: changeSet,
      selection: EditorSelection.create(
        nextRanges,
        Math.min(nextMainIndex, nextRanges.length - 1),
      ),
      userEvent: "input",
    });
    return true;
  };
}

export const toUpperCase = mapCase(true);
export const toLowerCase = mapCase(false);

export const EDITOR_COMMAND_IMPL: Record<
  EditorEditingCommandId,
  StateCommand
> = {
  "editor.addCursorAbove": addCursorAbove,
  "editor.addCursorBelow": addCursorBelow,
  "editor.splitSelectionIntoLines": splitSelectionIntoLines,
  "editor.selectNextOccurrence": selectNextOccurrence,
  "editor.skipAndSelectNextOccurrence": skipAndSelectNextOccurrence,
  "editor.selectAllOccurrences": selectAllOccurrences,
  "editor.undoSelection": undoSelection,
  "editor.joinLines": joinLines,
  "editor.sortSelectedLines": sortSelectedLines,
  "editor.duplicateSelection": duplicateSelection,
  "editor.toUpperCase": toUpperCase,
  "editor.toLowerCase": toLowerCase,
};
