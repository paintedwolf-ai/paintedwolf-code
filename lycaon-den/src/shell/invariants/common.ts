import {
  loadTypeScriptCorpus,
  type TypeScriptSourceFile,
} from "../../test/source-corpus.ts";
import { spawnSync } from "node:child_process";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { expect } from "vitest";

const invariantsDir = join(dirname(fileURLToPath(import.meta.url)));
export const denSrc = join(invariantsDir, "../..");

export type InvariantClass = "forbidden" | "required";

export type InvariantEntry = {
  id: string;
  class: InvariantClass;
  pattern?: string;
  roots?: string;
  allowGlobs?: string[];
  note?: string;
  structural?: () => void | Promise<void>;
};

export const PROJECTS_REGISTRY_ALLOWLIST = [
  "platform/connection/app-connection.ts",
  "platform/connection/connection-reconcile.ts",
];

/** All non-test TypeScript/TSX sources under `components/shell`. */
export function shellCorpus(): readonly TypeScriptSourceFile[] {
  return loadTypeScriptCorpus(join(denSrc, "components/shell"), { excludeTests: true }).files;
}

/** Loads a single non-test TypeScript/TSX source under `lycaon-den/src` with its AST. */
export function denTypeScriptFile(rel: string): TypeScriptSourceFile {
  const file = loadTypeScriptCorpus(denSrc, { excludeTests: true }).file(rel);
  if (!file) {
    throw new Error(`TypeScript source file not found in den corpus: ${rel}`);
  }
  return file;
}

/** Combines all non-test shell sources under `components/shell`. */
export function shellSource(): string {
  return shellCorpus().map((file) => file.text).join("\n");
}

export function relativeToDenSrc(absPath: string): string {
  const norm = absPath.replace(/\\/g, "/");
  const root = denSrc.replace(/\\/g, "/") + "/";
  return norm.startsWith(root) ? norm.slice(root.length) : norm;
}

export function isAllowlisted(line: string, allowGlobs: string[]): boolean {
  const pathPart = line.split(":")[0] ?? line;
  const rel = relativeToDenSrc(pathPart);
  return allowGlobs.some((glob) => rel.endsWith(glob) || rel.includes(glob));
}

export function rgMatches(
  pattern: string,
  roots: string,
  excludeGlobs: string[] = [
    "*den-client-state-invariants*",
    "**/shell/invariants/**",
    "**/*.test.*",
  ],
): string[] {
  const args = ["-n", pattern, roots, ...excludeGlobs.flatMap((g) => ["-g", `!${g}`])];
  const result = spawnSync("rg", args, { encoding: "utf8" });
  if (result.error) {
    throw new Error(`rg failed for ${roots}: ${result.error.message}`);
  }
  if (result.status !== 0 && result.status !== 1) {
    throw new Error(
      `rg exited with status ${String(result.status)} for ${roots}: ${(result.stderr || "").trim()}`,
    );
  }
  const out = (result.stdout || "").trim();
  if (!out) return [];
  return out.split("\n").filter((line) => line.length > 0);
}

export function rgForbidden(
  pattern: string,
  roots: string,
  opts?: { allowGlobs?: string[]; excludeGlobs?: string[] },
): string[] {
  const matches = rgMatches(pattern, roots, opts?.excludeGlobs);
  const allow = opts?.allowGlobs ?? [];
  return matches.filter((m) => !isAllowlisted(m, allow));
}

export function rgRequired(
  pattern: string,
  roots: string,
  opts?: { excludeGlobs?: string[] },
): string[] {
  return rgMatches(pattern, roots, opts?.excludeGlobs);
}

export async function assertInvariant(entry: InvariantEntry): Promise<void> {
  if (entry.structural) {
    await entry.structural();
    return;
  }
  if (!entry.pattern || !entry.roots) {
    throw new Error(`${entry.id}: missing pattern/roots and no structural hook`);
  }
  if (entry.class === "forbidden") {
    const violations = rgForbidden(entry.pattern, entry.roots, {
      allowGlobs: entry.allowGlobs,
    });
    expect(
      violations,
      `${entry.id}${entry.note ? `: ${entry.note}` : ""}\n${violations.join("\n")}`,
    ).toEqual([]);
    return;
  }
  const hits = rgRequired(entry.pattern, entry.roots);
  expect(
    hits.length,
    `${entry.id}${entry.note ? `: ${entry.note}` : ""} — required pattern ${entry.pattern} missing in ${entry.roots}`,
  ).toBeGreaterThan(0);
}
