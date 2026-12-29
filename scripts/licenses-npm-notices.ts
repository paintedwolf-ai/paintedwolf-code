#!/usr/bin/env bun
import { existsSync, readFileSync, readdirSync, realpathSync, writeFileSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const SCRIPT_DIR = dirname(fileURLToPath(import.meta.url));
const ROOT = join(SCRIPT_DIR, "..");
const DEN = join(ROOT, "lycaon-den");

// These values do not identify a license.
const UNKNOWN = new Set([
  "",
  "unknown",
  "unlicensed",
  "see license in",
  "license",
  "proprietary",
  "null",
  "undefined",
]);

type Pkg = {
  name: string;
  version: string;
  license: string;
  licenseText: string | null;
  path: string;
};

function parseArgs(argv: string[]): { out: string | null; denDir: string } {
  let out: string | null = null;
  let denDir = DEN;
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === "--out" && argv[i + 1]) {
      out = argv[++i]!;
    } else if (argv[i] === "--den-dir" && argv[i + 1]) {
      denDir = resolve(argv[++i]!);
    }
  }
  return { out, denDir };
}

function readJSON(path: string): Record<string, unknown> | null {
  try {
    return JSON.parse(readFileSync(path, "utf8")) as Record<string, unknown>;
  } catch {
    return null;
  }
}

function normalizeLicense(raw: unknown): string {
  if (raw == null) return "";
  if (typeof raw === "string") return raw.trim();
  if (typeof raw === "object" && raw !== null && "type" in raw) {
    const t = (raw as { type?: unknown }).type;
    return typeof t === "string" ? t.trim() : "";
  }
  if (Array.isArray(raw)) {
    return raw
      .map((x) => normalizeLicense(x))
      .filter(Boolean)
      .join(" OR ");
  }
  return String(raw).trim();
}

function isUnknown(license: string): boolean {
  const lower = license.toLowerCase();
  if (UNKNOWN.has(lower)) return true;
  if (lower.startsWith("see license")) return true;
  if (lower.includes("unlicensed")) return true;
  return false;
}

function findLicenseFile(pkgDir: string): string | null {
  const names = [
    "LICENSE",
    "LICENSE.txt",
    "LICENSE.md",
    "LICENCE",
    "LICENCE.txt",
    "COPYING",
    "license",
    "license.md",
  ];
  for (const n of names) {
    const p = join(pkgDir, n);
    if (existsSync(p)) return p;
  }
  try {
    for (const ent of readdirSync(pkgDir)) {
      if (/^license/i.test(ent) || /^copying/i.test(ent)) {
        return join(pkgDir, ent);
      }
    }
  } catch {
    // An unreadable directory provides no license candidate.
  }
  return null;
}

function packageSubpath(name: string): string[] | null {
  if (name.startsWith("@")) {
    const [scope, pkg] = name.split("/");
    if (!scope || !pkg) return null;
    return [scope, pkg];
  }
  return [name];
}

function resolvePkgDirFrom(name: string, fromDir: string, denDir: string): string | null {
  const parts = packageSubpath(name);
  if (!parts) return null;
  const rootNm = join(denDir, "node_modules");
  let realRootNm = rootNm;
  try {
    realRootNm = realpathSync(rootNm);
  } catch {
    realRootNm = rootNm;
  }

  const searchAncestors = (start: string, stopAt: string): string | null => {
    let cur = start;
    while (true) {
      const candidate = join(cur, "node_modules", ...parts);
      if (existsSync(join(candidate, "package.json"))) {
        return candidate;
      }
      if (cur === stopAt) return null;
      const parent = dirname(cur);
      if (parent === cur) return null;
      cur = parent;
    }
  };

  // First check direct nested node_modules, then realpath ancestors inside the
  // virtual store (e.g. bun's .bun/<pkg>/node_modules), then logical ancestors.
  const direct = join(fromDir, "node_modules", ...parts);
  if (existsSync(join(direct, "package.json"))) {
    return direct;
  }
  try {
    const realFrom = realpathSync(fromDir);
    if (realFrom !== fromDir && realFrom.startsWith(realRootNm + "/")) {
      const inStore = searchAncestors(realFrom, realRootNm);
      if (inStore) return inStore;
    }
  } catch {
    // Fall through to logical ancestor walk.
  }
  return searchAncestors(fromDir, denDir);
}

function collectProductionPkgs(denDir: string): Pkg[] {
  const rootPkg = readJSON(join(denDir, "package.json"));
  if (!rootPkg) {
    throw new Error(`missing ${join(denDir, "package.json")}`);
  }
  const deps = (rootPkg.dependencies ?? {}) as Record<string, string>;
  const queue: Array<{ name: string; fromDir: string }> = Object.keys(deps).map((name) => ({
    name,
    fromDir: denDir,
  }));
  const visitedDirs = new Set<string>();
  const emitted = new Set<string>();
  const out: Pkg[] = [];

  while (queue.length > 0) {
    const { name, fromDir } = queue.shift()!;
    const dir = resolvePkgDirFrom(name, fromDir, denDir);
    if (!dir) {
      throw new Error(`production dependency ${name} not installed under node_modules (from ${fromDir})`);
    }
    let canonicalDir = dir;
    try {
      canonicalDir = realpathSync(dir);
    } catch {
      canonicalDir = dir;
    }
    if (visitedDirs.has(canonicalDir)) continue;
    visitedDirs.add(canonicalDir);

    const meta = readJSON(join(dir, "package.json"));
    if (!meta) {
      throw new Error(`missing package.json for ${name} at ${dir}`);
    }
    const version = String(meta.version ?? "");
    const license = normalizeLicense(meta.license);
    if (isUnknown(license)) {
      throw new Error(
        `unclassifiable license for npm package ${name}@${version} (got ${JSON.stringify(meta.license)})`,
      );
    }
    const key = `${name}@${version}`;
    if (!emitted.has(key)) {
      emitted.add(key);
      const licPath = findLicenseFile(dir);
      let licenseText: string | null = null;
      if (licPath) {
        try {
          licenseText = readFileSync(licPath, "utf8");
        } catch {
          licenseText = null;
        }
      }
      out.push({
        name,
        version,
        license,
        licenseText,
        path: relative(denDir, dir),
      });
    }

    const childDeps = (meta.dependencies ?? {}) as Record<string, string>;
    for (const child of Object.keys(childDeps)) {
      queue.push({ name: child, fromDir: dir });
    }
  }

  out.sort((a, b) => a.name.localeCompare(b.name) || a.version.localeCompare(b.version));
  return out;
}

function renderMarkdown(pkgs: Pkg[]): string {
  const lines: string[] = [
    "## Den npm packages",
    "",
    "Production dependency graph for `lycaon-den/` (direct + transitive).",
    "",
  ];
  for (const p of pkgs) {
    lines.push(`### ${p.name}@${p.version}`);
    lines.push("");
    lines.push(`- License: ${p.license}`);
    lines.push("");
    if (p.licenseText && p.licenseText.trim()) {
      lines.push("```");
      lines.push(p.licenseText.trimEnd());
      lines.push("```");
      lines.push("");
    }
  }
  return lines.join("\n");
}

function main(): void {
  const { out, denDir } = parseArgs(process.argv.slice(2));
  const nm = join(denDir, "node_modules");
  if (!existsSync(nm)) {
    throw new Error(`missing ${nm} — run bun install in lycaon-den first`);
  }
  const pkgs = collectProductionPkgs(denDir);
  if (pkgs.length === 0) {
    throw new Error("no production npm packages found");
  }
  const md = renderMarkdown(pkgs);
  if (out) {
    writeFileSync(out, md, "utf8");
  } else {
    process.stdout.write(md);
  }
  console.error(`licenses-npm-notices: ${pkgs.length} packages`);
}

main();
