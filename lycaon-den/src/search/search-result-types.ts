import type { SearchHit } from "../api/types.ts";

/**
 * One family of search results. Each is a Crossbar tab, a section of
 * Everything, and a selector in the Search view, so the three always agree
 * on what a family holds.
 */
export type SearchResultTypeId = "messages" | "files" | "symbols" | "code" | "evidence";

export type SearchResultType = {
  id: SearchResultTypeId;
  label: string;
  /** Host hit kinds in the family; its query filter is their OR group. */
  kinds: readonly string[];
  emptyLabel: string;
};

export type SearchHitKind =
  | "message"
  | "file"
  | "symbol"
  | "code"
  | "finding"
  | "evidence"
  | "claim"
  | "tool"
  | "web"
  | "artifact"
  | "outcome"
  | "network";

export type SearchHitKindMeta = {
  readonly family: SearchResultTypeId | null;
  readonly label: string;
  readonly openTarget: "open" | "chat";
  readonly preview: "none" | "code" | "tool" | "prose";
};

/** Single exhaustive presentation and family table for known host hit kinds. */
export const SEARCH_HIT_KIND_META = {
  message: { family: "messages", label: "Message", openTarget: "chat", preview: "prose" },
  file: { family: "files", label: "File", openTarget: "open", preview: "none" },
  symbol: { family: "symbols", label: "Symbol", openTarget: "open", preview: "code" },
  code: { family: "code", label: "Code", openTarget: "open", preview: "code" },
  finding: { family: null, label: "Finding", openTarget: "open", preview: "prose" },
  evidence: { family: "evidence", label: "Evidence", openTarget: "chat", preview: "prose" },
  claim: { family: "evidence", label: "Claim", openTarget: "chat", preview: "prose" },
  tool: { family: "evidence", label: "Tool", openTarget: "chat", preview: "tool" },
  web: { family: "evidence", label: "Web", openTarget: "open", preview: "prose" },
  artifact: { family: "evidence", label: "Artifact", openTarget: "open", preview: "prose" },
  outcome: { family: "evidence", label: "Outcome", openTarget: "open", preview: "prose" },
  network: { family: "evidence", label: "Network", openTarget: "open", preview: "prose" },
} as const satisfies Record<SearchHitKind, SearchHitKindMeta>;

export function isSearchHitKind(value: string): value is SearchHitKind {
  return Object.hasOwn(SEARCH_HIT_KIND_META, value);
}

export function normalizeSearchHitKind(raw: string): SearchHitKind | undefined {
  const normalized = raw.trim().toLowerCase();
  return isSearchHitKind(normalized) ? normalized : undefined;
}

const kindsForFamily = (family: SearchResultTypeId): readonly SearchHitKind[] =>
  (Object.keys(SEARCH_HIT_KIND_META) as SearchHitKind[]).filter(
    (kind) => SEARCH_HIT_KIND_META[kind].family === family,
  );

/** Tab and selector order. */
export const SEARCH_RESULT_TYPES: readonly SearchResultType[] = [
  {
    id: "messages",
    label: "Messages",
    kinds: kindsForFamily("messages"),
    emptyLabel: "No messages match",
  },
  {
    id: "files",
    label: "Files",
    kinds: kindsForFamily("files"),
    emptyLabel: "No files match",
  },
  {
    id: "symbols",
    label: "Symbols",
    kinds: kindsForFamily("symbols"),
    emptyLabel: "No symbols match",
  },
  {
    id: "code",
    label: "Code",
    kinds: kindsForFamily("code"),
    emptyLabel: "No code matches",
  },
  {
    id: "evidence",
    label: "Evidence",
    kinds: kindsForFamily("evidence"),
    emptyLabel: "No evidence matches",
  },
] as const;

export const SEARCH_RESULT_TYPE_BY_ID: Record<SearchResultTypeId, SearchResultType> =
  Object.fromEntries(SEARCH_RESULT_TYPES.map((type) => [type.id, type])) as Record<
    SearchResultTypeId,
    SearchResultType
  >;

export function hitInResultType(hit: SearchHit, id: SearchResultTypeId): boolean {
  const kind = normalizeSearchHitKind(hit.hit_kind);
  return kind !== undefined && SEARCH_HIT_KIND_META[kind].family === id;
}

export function isSearchResultTypeId(value: string): value is SearchResultTypeId {
  return SEARCH_RESULT_TYPES.some((type) => type.id === value);
}
