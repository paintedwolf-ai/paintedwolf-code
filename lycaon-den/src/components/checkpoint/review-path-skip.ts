import type { ContentReviewRule } from "../../api/types.ts";

const GLOB_METACHARS = /[*?[]/;

/** Normalizes a repo-relative path to slash form matching host pathglob.NormalizeRel. */
export function normalizeReviewPath(value: string): string {
  const cleaned = value.trim().replaceAll("\\", "/").replace(/^\.\//, "").replace(/^\/+|\/+$/g, "");
  if (!cleaned || cleaned === "." || cleaned === ".." || cleaned.startsWith("../")) {
    return "";
  }
  return cleaned;
}

function hasGlobMetacharacters(value: string): boolean {
  return GLOB_METACHARS.test(value);
}

function segmentMatches(pattern: string, candidate: string): boolean {
  // Translate a single POSIX glob segment (*, ?, [...]) into a RegExp without
  // matching path separators.
  let re = "^";
  for (let i = 0; i < pattern.length; i++) {
    const ch = pattern[i]!;
    if (ch === "*") {
      re += "[^/]*";
    } else if (ch === "?") {
      re += "[^/]";
    } else if (ch === "[") {
      const end = pattern.indexOf("]", i + 1);
      if (end === -1) {
        re += "\\[";
      } else {
        let body = pattern.slice(i + 1, end);
        if (body.startsWith("!")) body = "^" + body.slice(1);
        re += "[" + body + "]";
        i = end;
      }
    } else if ("\\^$.|+(){}".includes(ch)) {
      re += "\\" + ch;
    } else {
      re += ch;
    }
  }
  re += "$";
  try {
    return new RegExp(re).test(candidate);
  } catch {
    return true;
  }
}

function matchSegments(patternSegs: string[], candSegs: string[], pi = 0, ci = 0): boolean {
  while (pi < patternSegs.length) {
    const seg = patternSegs[pi]!;
    if (seg === "**") {
      // Trailing ** requires at least one segment, matching host pathglob.Match.
      if (pi === patternSegs.length - 1) return ci < candSegs.length;
      for (let next = ci; next <= candSegs.length; next++) {
        if (matchSegments(patternSegs, candSegs, pi + 1, next)) return true;
      }
      return false;
    }
    if (ci >= candSegs.length || !segmentMatches(seg, candSegs[ci]!)) return false;
    pi++;
    ci++;
  }
  return ci === candSegs.length;
}

function ruleAppliesToTool(rule: ContentReviewRule, tool: string): boolean {
  const ruleTool = rule.tool?.trim() ?? "";
  return ruleTool === "" || ruleTool === tool;
}

function ruleIsActive(rule: ContentReviewRule, nowMs: number): boolean {
  const until = rule.disabled_until?.trim();
  if (!until) return true;
  const parsed = Date.parse(until);
  return Number.isNaN(parsed) || parsed > nowMs;
}

function ruleIsExactPathFor(rule: ContentReviewRule, tool: string, normalizedTarget: string): boolean {
  if (!ruleAppliesToTool(rule, tool)) return false;
  const rawPattern = rule.path.trim();
  if (hasGlobMetacharacters(rawPattern)) return false;
  const normalizedPattern = normalizeReviewPath(rawPattern);
  return normalizedPattern !== "" && normalizedPattern === normalizedTarget;
}

/**
 * Reports whether a non-exact rule covers normalizedTarget under host
 * reviewPathCovers / pathglob.Covers semantics (wildcard, glob, root, or
 * ancestor directory prefix).
 */
function ruleCoversPathBroadly(rule: ContentReviewRule, tool: string, normalizedTarget: string): boolean {
  if (!ruleAppliesToTool(rule, tool)) return false;
  const rawPattern = rule.path.trim();
  if (rawPattern === "" || rawPattern === "." || rawPattern === "*" || rawPattern === "**") {
    return true;
  }
  if (hasGlobMetacharacters(rawPattern)) {
    const cleaned = rawPattern.replaceAll("\\", "/").replace(/^\.\//, "").replace(/^\/+|\/+$/g, "");
    if (!cleaned || cleaned === "**") return true;
    return matchSegments(cleaned.split("/"), normalizedTarget.split("/"));
  }
  const normalizedPattern = normalizeReviewPath(rawPattern);
  if (!normalizedPattern) return false;
  return normalizedTarget.startsWith(normalizedPattern + "/");
}

export type ReviewPathSkipPlan =
  | { safe: true; reviewPaths: ContentReviewRule[] }
  | { safe: false; reason: "invalid_path" | "metacharacter_path" | "broad_rule_active" | "no_exact_rule" };

/**
 * Computes a single-path review skip update using only existing exact-path
 * rules. Never rewrites or removes broad rules (wildcards, globs, or parent
 * directories) and rejects paths containing glob metacharacters so sibling
 * protection cannot be weakened.
 */
export function planReviewPathSkip(
  rules: readonly ContentReviewRule[] | undefined,
  tool: string,
  rawPath: string,
  mode: "day" | "always",
  nowMs = Date.now(),
): ReviewPathSkipPlan {
  const trimmedPath = rawPath.trim();
  if (hasGlobMetacharacters(trimmedPath)) {
    return { safe: false, reason: "metacharacter_path" };
  }
  const targetPath = normalizeReviewPath(trimmedPath);
  if (!targetPath) {
    return { safe: false, reason: "invalid_path" };
  }
  const normalizedTool = tool.trim() || "write";
  const current = rules ?? [];

  let exactMatches = 0;
  for (const rule of current) {
    if (ruleIsExactPathFor(rule, normalizedTool, targetPath)) {
      exactMatches++;
    } else if (ruleIsActive(rule, nowMs) && ruleCoversPathBroadly(rule, normalizedTool, targetPath)) {
      return { safe: false, reason: "broad_rule_active" };
    }
  }
  if (exactMatches === 0) {
    return { safe: false, reason: "no_exact_rule" };
  }

  if (mode === "always") {
    return {
      safe: true,
      reviewPaths: current.filter((rule) => !ruleIsExactPathFor(rule, normalizedTool, targetPath)),
    };
  }
  const disabledUntil = new Date(nowMs + 24 * 60 * 60 * 1000).toISOString();
  return {
    safe: true,
    reviewPaths: current.map((rule) =>
      ruleIsExactPathFor(rule, normalizedTool, targetPath)
        ? { ...rule, disabled_until: disabledUntil }
        : rule,
    ),
  };
}

/** Reports whether a single-path skip can be safely represented for (tool, path). */
export function canSafelySkipReviewPath(
  rules: readonly ContentReviewRule[] | undefined,
  tool: string,
  rawPath: string,
  nowMs = Date.now(),
): boolean {
  return planReviewPathSkip(rules, tool, rawPath, "day", nowMs).safe;
}
