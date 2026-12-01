import type { NavigationReference } from "../../api/types.ts";

export type ProseNavigationIndex = {
  /** Identical reference sets share a cache key. */
  key: string;
  /** Mention lookup for the current occurrence. */
  mentions: Map<string, NavigationReference>;
  references: Map<string, NavigationReference>;
  occurrences: Map<string, NavigationReference[]>;
  positions: Map<string, number>;
};

export function buildProseNavigationIndex(
  refs: readonly NavigationReference[] | null | undefined,
): ProseNavigationIndex | undefined {
  if (!refs || refs.length === 0) return undefined;
  const mentions = new Map<string, NavigationReference>();
  const references = new Map<string, NavigationReference>();
  const occurrences = new Map<string, NavigationReference[]>();
  for (const ref of refs) {
    if (!ref.mention || !ref.path || !ref.project_id || !ref.status) continue;
    mentions.set(ref.mention, ref);
    references.set(ref.id, ref);
    const key = JSON.stringify([ref.syntax, ref.mention]);
    occurrences.set(key, [...(occurrences.get(key) ?? []), ref]);
  }
  if (references.size === 0) return undefined;
  return { key: JSON.stringify(refs), mentions, references, occurrences, positions: new Map() };
}

export function navigationOccurrence(candidate: string, syntax: string, index?: ProseNavigationIndex): ProseNavigationIndex | undefined {
  if (!index) return undefined;
  const key = JSON.stringify([syntax, candidate]);
  const position = index.positions.get(key) ?? 0;
  index.positions.set(key, position + 1);
  const ref = index.occurrences.get(key)?.[position];
  return { ...index, mentions: new Map(ref ? [[candidate, ref]] : []) };
}
