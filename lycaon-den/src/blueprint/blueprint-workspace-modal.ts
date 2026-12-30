export type BlueprintReviewView = "preview" | "code";

const LEADING_FRONTMATTER_RE = /^---\r?\n(?:[\s\S]*?\r?\n)?---\r?\n?/;
const INVISIBLE_BLUEPRINT_CHAR_RE =
  /[\u00AD\u034F\u061C\u115F\u1160\u17B4\u17B5\u180E\u200B-\u200F\u202A-\u202E\u2060-\u2064\u2066-\u2069\uFEFF\u{E0000}-\u{E007F}]/gu;

/** Replaces zero-width and direction-control characters with visible U+XXXX codes. */
export function revealInvisibleBlueprintChars(text: string): string {
  return text.replace(INVISIBLE_BLUEPRINT_CHAR_RE, (ch) => {
    const code = ch.codePointAt(0);
    return code === undefined
      ? ch
      : `[U+${code.toString(16).toUpperCase().padStart(4, "0")}]`;
  });
}

function fenceForCodeBlock(text: string): string {
  let longest = 2;
  for (const match of text.matchAll(/`+/g)) {
    if (match[0].length > longest) longest = match[0].length;
  }
  return "`".repeat(longest + 1);
}

/** Renders leading frontmatter as a fenced code block and reveals invisible chars. */
export function blueprintPreviewSource(content: string): string {
  const match = LEADING_FRONTMATTER_RE.exec(content);
  let formatted = content;
  if (match) {
    const frontmatter = match[0].replace(/\r?\n$/, "");
    const rest = content.slice(match[0].length);
    const fence = fenceForCodeBlock(frontmatter);
    const block = `${fence}yaml\n${frontmatter}\n${fence}`;
    formatted = rest ? `${block}\n\n${rest}` : block;
  }
  return revealInvisibleBlueprintChars(formatted);
}

const LEADING_TITLE_HEADING_RE = /^\s*#(?!#)[^\n]*\n?/;
const TITLE_ONLY_FM_LINE_RE = /^(?:title\s*:.*)?$/;

function hasOnlyTitleFrontmatter(frontmatterBlock: string): boolean {
  const lines = frontmatterBlock.replace(/\r?\n$/, "").split(/\r?\n/).slice(1, -1);
  return lines.every((line) => TITLE_ONLY_FM_LINE_RE.test(line.trim()));
}

/** True for a stub: title-only frontmatter and at most a title heading, no body. */
export function blueprintIsTitleOnly(content: string): boolean {
  const match = LEADING_FRONTMATTER_RE.exec(content);
  if (match && !hasOnlyTitleFrontmatter(match[0])) return false;
  const body = match ? content.slice(match[0].length) : content;
  return body.replace(LEADING_TITLE_HEADING_RE, "").trim() === "";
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
