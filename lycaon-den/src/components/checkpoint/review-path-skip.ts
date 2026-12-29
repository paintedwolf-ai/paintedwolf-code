import type { ContentReviewRule } from "../../api/types.ts";

const GLOB_METACHARS = /[*?[\]\\]/;

function normalizeLiteralRelPath(value: string): string {
  const trimmed = value.trim();
  if (!trimmed || GLOB_METACHARS.test(trimmed) || trimmed.startsWith("/")) {
    return "";
  }
  const stripped = trimmed.replace(/^\.\//, "").replace(/\/+$/, "");
  if (!stripped || stripped === "." || stripped === ".." || stripped.startsWith("../") || stripped.includes("/../")) {
    return "";
  }
  return stripped;
}

function ruleIsActive(rule: ContentReviewRule, nowMs: number): boolean {
  const until = rule.disabled_until_at?.trim();
  if (!until) return true;
  const parsed = Date.parse(until);
  return Number.isNaN(parsed) || parsed <= nowMs;
}

/**
 * Conservative UI-affordance check for offering single-path review skip.
 * Does not implement glob matching: any active glob/wildcard/directory/cross-tool
 * rule declines conservatively, and the host skip-path endpoint remains the sole
 * authority on commit.
 */
export function canSafelySkipReviewPath(
  rules: readonly ContentReviewRule[] | undefined,
  tool: string,
  rawPath: string,
  nowMs = Date.now(),
  inheritedRules?: readonly ContentReviewRule[],
): boolean {
  const targetPath = normalizeLiteralRelPath(rawPath);
  if (!targetPath) return false;
  const normalizedTool = tool.trim() || "write";

  for (const rule of inheritedRules ?? []) {
    if (!ruleIsActive(rule, nowMs)) continue;
    const ruleTool = rule.tool?.trim() ?? "";
    if (ruleTool !== "" && ruleTool !== normalizedTool) continue;
    const patternLiteral = normalizeLiteralRelPath(rule.path.trim());
    if (!patternLiteral || patternLiteral === targetPath || targetPath.startsWith(patternLiteral + "/")) {
      return false;
    }
  }

  const current = rules ?? [];

  let exactMatches = 0;
  for (const rule of current) {
    const ruleTool = rule.tool?.trim() ?? "";
    if (ruleTool !== "" && ruleTool !== normalizedTool) continue;

    const rawPattern = rule.path.trim();
    const patternLiteral = normalizeLiteralRelPath(rawPattern);
    if (ruleTool === normalizedTool && patternLiteral !== "" && patternLiteral === targetPath) {
      exactMatches++;
      continue;
    }
    if (!ruleIsActive(rule, nowMs)) continue;
    // Any active glob, root wildcard, cross-tool exact rule, or ancestor
    // directory prefix declines conservatively; host validates authoritatively.
    if (!patternLiteral || patternLiteral === targetPath || targetPath.startsWith(patternLiteral + "/")) {
      return false;
    }
  }
  return exactMatches > 0;
}
