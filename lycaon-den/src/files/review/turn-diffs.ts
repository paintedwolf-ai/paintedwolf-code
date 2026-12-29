import type { LycaonClient } from "../../api/client.ts";
import type { SourceWalkFile } from "../../api/types.ts";
import { turnBaseline } from "./review-model.ts";
import { mergeSourceWalkFiles } from "../source/source-walk-pages.ts";
import { sourceCacheBytes } from "../source/source-cache-size.ts";
import { DIFFS_FILE_CAP } from "./diffs-inventory.ts";
import { diffsAddressKey, type TurnDiffsAddress } from "./diffs-address.ts";

/** The baseline the review lens resolves its "this turn" scope to, for one turn. */
export function turnDiffsBaseline(target: Pick<TurnDiffsAddress, "sessionId" | "turn">): string {
  return turnBaseline(target.sessionId, target.turn);
}

const PAGE_LIMIT = 500;
const MAX_WALK_PAGES = 20;

export type TurnDiffs = {
  files: readonly SourceWalkFile[];
  /** Whether the turn walk was cut short by the file cap or page cap. */
  truncated: boolean;
};

async function fetchTurnDiffs(
  client: LycaonClient,
  projectId: string,
  target: TurnDiffsAddress,
  markUserEdits: boolean,
): Promise<TurnDiffs> {
  const baseline = turnDiffsBaseline(target);
  const files: SourceWalkFile[] = [];
  const seenCursors = new Set<string>();
  let cursor: string | undefined;
  let truncated = false;
  let pages = 0;
  for (;;) {
    const page = await client.listProjectSourceWalk(projectId, {
      baseline,
      limit: PAGE_LIMIT,
      cursor,
      sessionId: target.sessionId,
      markUserEdits,
    });
    pages += 1;
    files.push(...page.files);
    const next = page.next_cursor;
    if (!next) break;
    if (seenCursors.has(next)) {
      throw new Error("The turn's changes could not be read completely. Try again.");
    }
    seenCursors.add(next);
    if (mergeSourceWalkFiles(files).length >= DIFFS_FILE_CAP || pages >= MAX_WALK_PAGES) {
      truncated = true;
      break;
    }
    cursor = next;
  }
  const merged = mergeSourceWalkFiles(files);
  const exceedsCap = merged.length > DIFFS_FILE_CAP;
  return {
    files: exceedsCap ? merged.slice(0, DIFFS_FILE_CAP) : merged,
    truncated: truncated || exceedsCap,
  };
}

const MAX_PAGES = 8;
const MAX_BYTES = 8 * 1024 * 1024;
type Entry = {
  client: LycaonClient;
  projectId: string;
  key: string;
  markUserEdits: boolean;
  generation: number;
  bytes: number;
  value?: TurnDiffs;
  pending?: Promise<TurnDiffs>;
};
const entries: Entry[] = [];
const invalidationListeners = new Set<(projectId: string | undefined) => void>();

/** Observes turn inventory invalidations so open turn pages reload their file list. */
export function subscribeTurnDiffsInvalidation(
  fn: (projectId: string | undefined) => void,
): () => void {
  invalidationListeners.add(fn);
  return () => invalidationListeners.delete(fn);
}

/** Source changes drop cached turn inventories. */
export function invalidateTurnDiffs(projectId?: string): void {
  const id = projectId?.trim();
  for (const entry of entries) {
    if (id !== undefined && entry.projectId !== id) continue;
    entry.generation++;
    entry.value = undefined;
    entry.bytes = 0;
    entry.pending = undefined;
  }
  for (const fn of invalidationListeners) fn(id);
}

function touch(entry: Entry): void {
  const at = entries.indexOf(entry);
  if (at >= 0) entries.splice(at, 1);
  entries.push(entry);
  let bytes = entries.reduce((total, held) => total + held.bytes, 0);
  while (entries.length > MAX_PAGES || bytes > MAX_BYTES) {
    const oldest = entries.shift();
    if (!oldest) break;
    bytes -= oldest.bytes;
  }
}

/** Shares one bounded inventory per turn across the tab and its reopens. */
export function loadTurnDiffs(
  client: LycaonClient,
  projectId: string,
  target: TurnDiffsAddress,
  markUserEdits: boolean,
): Promise<TurnDiffs> {
  const id = projectId.trim();
  const key = diffsAddressKey(target);
  let entry = entries.find((held) =>
    held.client === client && held.projectId === id && held.key === key && held.markUserEdits === markUserEdits,
  );
  if (!entry) entry = { client, projectId: id, key, markUserEdits, generation: 0, bytes: 0 };
  touch(entry);
  if (entry.value) return Promise.resolve(entry.value);
  if (entry.pending) return entry.pending;
  const held = entry;
  const generation = held.generation;
  const pending = fetchTurnDiffs(client, id, target, markUserEdits).then((value) => {
    if (held.generation === generation && entries.includes(held)) {
      held.bytes = sourceCacheBytes(value, MAX_BYTES);
      if (held.bytes > MAX_BYTES) entries.splice(entries.indexOf(held), 1);
      else {
        held.value = value;
        touch(held);
      }
    }
    return value;
  }).finally(() => { if (held.pending === pending) held.pending = undefined; });
  held.pending = pending;
  return pending;
}

export function resetTurnDiffsForTests(): void {
  entries.length = 0;
}
