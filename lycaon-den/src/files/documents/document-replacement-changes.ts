import { ChangeSet, type ChangeSpec, type Text } from "@codemirror/state";
import { diffLines } from "diff";

// Broad replacements preserve unchanged text identities.
export function documentReplacementChanges(before: Text, changes: ChangeSet): ChangeSet {
  const result: ChangeSpec[] = [];
  changes.iterChanges((from, to, _newFrom, _newTo, inserted) => {
    const oldText = before.sliceString(from, to);
    const newText = inserted.toString();
    const parts = diffLines(oldText, newText, { maxEditLength: 2000, timeout: 25 });
    if (!parts) {
      appendReplacement(result, from, oldText, newText);
      return;
    }
    let position = from;
    let removed = "";
    let added = "";
    const flush = () => {
      appendReplacement(result, position, removed, added);
      position += removed.length;
      removed = added = "";
    };
    for (const part of parts) {
      if (part.removed) removed += part.value;
      else if (part.added) added += part.value;
      else { flush(); position += part.value.length; }
    }
    flush();
  });
  return ChangeSet.of(result, before.length);
}

// Unchanged ends stop at whole words. Letters two words merely share would
// otherwise vanish when a concurrent edit deletes the old word.
function appendReplacement(result: ChangeSpec[], offset: number, before: string, after: string): void {
  const old = Array.from(before), next = Array.from(after);
  let start = 0;
  while (start < old.length && start < next.length && old[start] === next[start]) start++;
  while (start > 0 && word(old[start - 1]) && (word(old[start]) || word(next[start]))) start--;
  let oldEnd = old.length;
  let newEnd = next.length;
  while (oldEnd > start && newEnd > start && old[oldEnd - 1] === next[newEnd - 1]) { oldEnd--; newEnd--; }
  while (oldEnd < old.length && word(old[oldEnd]) &&
    (oldEnd > start && word(old[oldEnd - 1]) || newEnd > start && word(next[newEnd - 1]))) { oldEnd++; newEnd++; }
  if (start === oldEnd && start === newEnd) return;
  const from = offset + length(old, 0, start);
  result.push({ from, to: from + length(old, start, oldEnd), insert: next.slice(start, newEnd).join("") });
}

function word(character: string | undefined): boolean {
  return character !== undefined && /[\p{L}\p{N}\p{M}_]/u.test(character);
}

function length(characters: string[], from: number, to: number): number {
  let units = 0;
  for (let index = from; index < to; index++) units += characters[index]!.length;
  return units;
}
