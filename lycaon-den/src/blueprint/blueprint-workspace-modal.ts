export { revealInvisibleBlueprintChars } from "../chat/markdown/markdown-render.ts";

export type BlueprintReviewView = "preview" | "code";

const LEADING_FRONTMATTER_RE = /^---\r?\n(?:[\s\S]*?\r?\n)??---(?:\r?\n|$)/;

function fenceForCodeBlock(text: string): string {
  let longest = 2;
  for (const match of text.matchAll(/`+/g)) {
    if (match[0].length > longest) longest = match[0].length;
  }
  return "`".repeat(longest + 1);
}

/** Renders leading frontmatter as a fenced code block for blueprint previews. */
export function blueprintPreviewSource(content: string): string {
  const match = LEADING_FRONTMATTER_RE.exec(content);
  if (!match) return content;
  const frontmatter = match[0].replace(/\r?\n$/, "");
  const rest = content.slice(match[0].length);
  const fence = fenceForCodeBlock(frontmatter);
  const block = `${fence}yaml\n${frontmatter}\n${fence}`;
  return rest ? `${block}\n\n${rest}` : block;
}

const SINGLE_TITLE_HEADING_RE = /^#(?!#)[ \t]+([^\r\n]*?)(?:[ \t]+#+)?$/;
const TITLE_FM_LINE_RE = /^title\s*:(.*)$/;

function unquoteYamlScalar(raw: string): string {
  const trimmed = raw.trim();
  if (
    trimmed.length >= 2 &&
    ((trimmed.startsWith('"') && trimmed.endsWith('"')) ||
      (trimmed.startsWith("'") && trimmed.endsWith("'")))
  ) {
    return trimmed.slice(1, -1).trim();
  }
  return trimmed;
}

function parseTitleOnlyFrontmatter(
  frontmatterBlock: string,
): { ok: boolean; title: string | null } {
  const lines = frontmatterBlock
    .replace(/\r?\n$/, "")
    .split(/\r?\n/)
    .slice(1, -1);
  let title: string | null = null;
  for (const line of lines) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const match = TITLE_FM_LINE_RE.exec(trimmed);
    if (!match || title !== null) return { ok: false, title: null };
    title = unquoteYamlScalar(match[1] ?? "");
  }
  return { ok: true, title };
}

/** True for a stub carrying nothing beyond the exact title shown on the card. */
export function blueprintIsTitleOnly(
  content: string,
  cardTitle?: string | null,
): boolean {
  const expectedTitle = cardTitle?.trim() || null;
  const match = LEADING_FRONTMATTER_RE.exec(content);
  let fmTitle: string | null = null;
  if (match) {
    const parsed = parseTitleOnlyFrontmatter(match[0]);
    if (!parsed.ok) return false;
    fmTitle = parsed.title;
    if (fmTitle !== null && expectedTitle !== null && fmTitle !== expectedTitle) {
      return false;
    }
  }
  const body = (match ? content.slice(match[0].length) : content).trim();
  if (body === "") return true;
  if (/[\r\n]/.test(body)) return false;
  const heading = SINGLE_TITLE_HEADING_RE.exec(body);
  if (!heading) return false;
  const headingText = (heading[1] ?? "").trim();
  if (expectedTitle !== null && headingText !== expectedTitle) return false;
  if (fmTitle !== null && headingText !== fmTitle) return false;
  return true;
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
