export type BlueprintReviewView = "preview" | "code";

const LEADING_FRONTMATTER_RE = /^---\r?\n(?:[\s\S]*?\r?\n)?---\r?\n?/;
const TASKS_BLOCK_START = "<!-- lycaon:tasks";
const TASKS_BLOCK_END = "-->";

/** Removes the raw tasks HTML comment block from rendered Markdown preview text. */
export function stripBlueprintTasksBlock(content: string): string {
  const start = content.indexOf(TASKS_BLOCK_START);
  if (start < 0) return content;
  const rest = content.slice(start + TASKS_BLOCK_START.length);
  const end = rest.indexOf(TASKS_BLOCK_END);
  if (end < 0) return content;
  const after = start + TASKS_BLOCK_START.length + end + TASKS_BLOCK_END.length;
  return `${content.slice(0, start)}${content.slice(after)}`;
}

/** True when content contains a tasks block marker. */
export function blueprintHasTasksBlock(content: string): boolean {
  return content.includes(TASKS_BLOCK_START);
}

/** Removes frontmatter and the raw tasks block already shown as structured DOM. */
export function blueprintPreviewSource(content: string): string {
  return stripBlueprintTasksBlock(content.replace(LEADING_FRONTMATTER_RE, ""));
}

const LEADING_TITLE_HEADING_RE = /^\s*#(?!#)[^\n]*\n?/;

/** True for a stub: frontmatter and at most a title heading, no body. */
export function blueprintIsTitleOnly(content: string): boolean {
  return (
    blueprintPreviewSource(content)
      .replace(LEADING_TITLE_HEADING_RE, "")
      .trim() === ""
  );
}

/** A new blueprint revision makes a new workspace offer for the same run. */
export function blueprintWorkspaceOfferKey(
  runId: string,
  revisionKey?: string | null,
): string {
  return `${runId.trim()}:${revisionKey?.trim() || "0"}`;
}

/** Tracks workspace offers across ChatView remounts. */
const offered = new Set<string>();

export function blueprintWorkspaceOffered(key: string): boolean {
  return offered.has(key);
}

export function markBlueprintWorkspaceOffered(key: string): void {
  offered.add(key);
}

export function resetBlueprintWorkspaceOffersForTests(): void {
  offered.clear();
}
