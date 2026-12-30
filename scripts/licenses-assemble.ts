#!/usr/bin/env bun
import { existsSync, mkdirSync, readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import { dirname, join, posix, relative } from "node:path";
import { fileURLToPath } from "node:url";

const SCRIPT_DIR = dirname(fileURLToPath(import.meta.url));
const ROOT = join(SCRIPT_DIR, "..");
const LICENSING = join(ROOT, "licensing");

type GoOverride = {
  path_prefix: string;
  license: string;
  note?: string;
  license_text_file?: string;
  // Separate license texts are keyed by their license identifiers.
  license_text_files?: Record<string, string>;
};

type CatalogPin = {
  file: string;
  entry: string;
};

type CatalogBinary = {
  name: string;
  version: string;
  license: string;
  source_url?: string;
  source_path?: string;
  license_text_file?: string;
  // Dependency attribution is separate from the binary's license text.
  notice_text_file?: string;
  notice_vars?: Record<string, string>;
  artifact_notice_file?: string;
  artifact_license_file?: string;
};

type RawCatalogBinary = {
  name: string;
  pin?: CatalogPin;
  version?: string;
  license: string;
  source_url?: string;
  source_path?: string;
  license_text_file?: string;
  notice_text_file?: string;
};

type CatalogArtifact = { name: string; artifact: string };
type Catalog = { binaries: CatalogBinary[] };

type CatalogRulePack = {
  name: string;
  version: string;
  license: string;
  source_url: string;
  license_text_file: string;
  notice_text_file?: string;
  notice_vars?: Record<string, string>;
};

type RawCatalogRulePack = {
  name: string;
  pin?: CatalogPin;
  version?: string;
  license: string;
  source_url?: string;
  license_text_file: string;
  notice_text_file?: string;
};

type RuleCatalog = { rule_packs: CatalogRulePack[] };

const COPYLEFT = /^(LGPL|GPL|AGPL|MPL)/i;

function argValue(argv: string[], name: string): string | null {
  const i = argv.indexOf(name);
  if (i >= 0 && argv[i + 1]) return argv[i + 1]!;
  return null;
}

function readText(path: string): string {
  return readFileSync(path, "utf8");
}

export function loadOverrides(): GoOverride[] {
  const path = join(LICENSING, "go-license-overrides.yaml");
  const doc = Bun.YAML.parse(readText(path)) as { overrides?: GoOverride[] };
  return doc.overrides ?? [];
}

type ResolvedPin = {
  version: string;
  source_url: string;
  notice_vars?: Record<string, string>;
};

function requireField(value: string | undefined, label: string, pinFile: string): string {
  if (!value || !value.trim()) {
    throw new Error(`pin ${pinFile} is missing required field ${label}`);
  }
  return value.trim();
}

function stripGoComments(source: string): string {
  let out = "";
  let i = 0;
  const n = source.length;
  while (i < n) {
    const ch = source[i]!;
    const nxt = i + 1 < n ? source[i + 1]! : "";
    if (ch === "/" && nxt === "/") {
      i += 2;
      while (i < n && source[i] !== "\n") i++;
    } else if (ch === "/" && nxt === "*") {
      i += 2;
      while (i < n && !(source[i] === "*" && i + 1 < n && source[i + 1] === "/")) {
        if (source[i] === "\n") out += "\n";
        i++;
      }
      i += 2;
    } else if (ch === '"') {
      out += ch;
      i++;
      while (i < n) {
        const c = source[i]!;
        out += c;
        i++;
        if (c === "\\" && i < n) {
          out += source[i]!;
          i++;
        } else if (c === '"') {
          break;
        }
      }
    } else if (ch === "`") {
      out += ch;
      i++;
      while (i < n) {
        const c = source[i]!;
        out += c;
        i++;
        if (c === "`") break;
      }
    } else {
      out += ch;
      i++;
    }
  }
  return out;
}

function resolvePin(pin: CatalogPin, rootDir: string): ResolvedPin {
  if (!pin || typeof pin.file !== "string" || !pin.file.trim() || typeof pin.entry !== "string" || !pin.entry.trim()) {
    throw new Error(`invalid pin specification: ${JSON.stringify(pin)}`);
  }
  const pinFile = pin.file.trim();
  const entry = pin.entry.trim();
  const fullPath = join(rootDir, pinFile);
  if (!existsSync(fullPath)) {
    throw new Error(`pin file does not exist: ${pinFile}`);
  }
  const raw = readText(fullPath);

  if (pinFile.endsWith("gitengine/pin.yaml")) {
    const doc = Bun.YAML.parse(raw) as {
      git_version?: string;
      lfs_version?: string;
      platforms?: Record<string, { build?: string }>;
    };
    const gitVersion = requireField(doc.git_version, "git_version", pinFile);
    if (entry === "git") {
      return { version: gitVersion, source_url: "https://github.com/git/git" };
    }
    if (entry === "git-lfs") {
      const lfsVersion = requireField(doc.lfs_version, "lfs_version", pinFile);
      return { version: lfsVersion, source_url: "https://github.com/git-lfs/git-lfs" };
    }
    if (entry === "paintedwolf-git") {
      const amd64Build = requireField(doc.platforms?.["linux-amd64"]?.build, "platforms.linux-amd64.build", pinFile);
      const arm64Build = requireField(doc.platforms?.["linux-arm64"]?.build, "platforms.linux-arm64.build", pinFile);
      if (amd64Build !== arm64Build) {
        throw new Error(`pin ${pinFile} has differing Linux builds: ${amd64Build} vs ${arm64Build}`);
      }
      const version = `${gitVersion}+${amd64Build}`;
      return {
        version,
        source_url: `https://github.com/paintedwolf-ai/paintedwolf-git/releases/download/v${version}/paintedwolf-git-${version}-source.tar.gz`,
      };
    }
    throw new Error(`unknown pin entry ${entry} in ${pinFile}`);
  }

  if (pinFile.endsWith("ocrengine/pin.yaml")) {
    const doc = Bun.YAML.parse(raw) as { engine_version?: string };
    const engineVersion = requireField(doc.engine_version, "engine_version", pinFile);
    const upstreamVersion = engineVersion.split("+")[0] ?? "";
    if (!upstreamVersion) {
      throw new Error(`pin ${pinFile} has empty upstream version in engine_version ${engineVersion}`);
    }
    if (entry === "tesseract") {
      return {
        version: upstreamVersion,
        source_url: `https://github.com/tesseract-ocr/tesseract/archive/refs/tags/${upstreamVersion}.tar.gz`,
      };
    }
    throw new Error(`unknown pin entry ${entry} in ${pinFile}`);
  }

  if (pinFile.endsWith("chrome_pin.go")) {
    if (entry !== "chrome-headless-shell") {
      throw new Error(`unknown pin entry ${entry} in ${pinFile}`);
    }
    const stripped = stripGoComments(raw);
    const match = stripped.match(/const\s+PinnedChromeHeadlessShell\s*=\s*"([^"]+)"/);
    if (!match || !match[1]) {
      throw new Error(`pin ${pinFile} is missing PinnedChromeHeadlessShell constant`);
    }
    return {
      version: match[1],
      source_url: "https://github.com/GoogleChromeLabs/chrome-for-testing",
    };
  }

  if (pinFile.endsWith("fonts/provenance.yaml")) {
    const doc = Bun.YAML.parse(raw) as {
      fonts?: Array<{ family?: string; release?: string; upstream?: string }>;
    };
    const font = (doc.fonts ?? []).find((item) => item.family === entry);
    if (!font) {
      throw new Error(`unknown font pin entry ${entry} in ${pinFile}`);
    }
    const release = requireField(font.release, `${entry}.release`, pinFile);
    const upstream = requireField(font.upstream, `${entry}.upstream`, pinFile);
    return {
      version: release.replace(/^v/, ""),
      source_url: upstream,
    };
  }

  if (pinFile.endsWith("third_party/mlx/pin.json")) {
    if (entry !== "mlx") {
      throw new Error(`unknown pin entry ${entry} in ${pinFile}`);
    }
    const doc = JSON.parse(raw) as {
      sources?: Array<{ name?: string; tag?: string; commit?: string; source_url?: string }>;
      mlx_sys_crate?: { version?: string; commit?: string; mlx_c_commit?: string };
      bialy_mlx_sys_crate?: { version?: string; commit?: string; mlx_c_commit?: string };
    };
    const sources = new Map((doc.sources ?? []).map((s) => [s.name ?? "", s]));
    const mlx = sources.get("mlx");
    if (!mlx) {
      throw new Error(`pin ${pinFile} is missing sources entry mlx`);
    }
    const tag = requireField(mlx.tag, "sources[mlx].tag", pinFile);
    const commit = requireField(mlx.commit, "sources[mlx].commit", pinFile);
    const baseUrl = requireField(mlx.source_url, "sources[mlx].source_url", pinFile).replace(/\/+$/, "");

    const gguflib = sources.get("gguflib");
    const fmt = sources.get("fmt");
    const jsonLib = sources.get("json");
    const metalCpp = sources.get("metal_cpp");
    const notice_vars: Record<string, string> = {
      "mlx_sys_crate.version": requireField(doc.mlx_sys_crate?.version, "mlx_sys_crate.version", pinFile),
      "mlx_sys_crate.mlx_c_commit": requireField(doc.mlx_sys_crate?.mlx_c_commit, "mlx_sys_crate.mlx_c_commit", pinFile),
      "bialy_mlx_sys_crate.version": requireField(doc.bialy_mlx_sys_crate?.version, "bialy_mlx_sys_crate.version", pinFile),
      "bialy_mlx_sys_crate.mlx_c_commit": requireField(doc.bialy_mlx_sys_crate?.mlx_c_commit, "bialy_mlx_sys_crate.mlx_c_commit", pinFile),
      "source.gguflib.commit": requireField(gguflib?.commit, "sources[gguflib].commit", pinFile),
      "source.fmt.tag": requireField(fmt?.tag, "sources[fmt].tag", pinFile),
      "source.json.version": requireField(jsonLib?.tag, "sources[json].tag", pinFile).replace(/^v/, ""),
      "source.metal_cpp.tag": requireField(metalCpp?.tag, "sources[metal_cpp].tag", pinFile),
    };
    return {
      version: tag.replace(/^v/, ""),
      source_url: `${baseUrl}/tree/${commit}`,
      notice_vars,
    };
  }

  if (pinFile.endsWith("decision-release.json")) {
    if (entry !== "laya-multilingual") {
      throw new Error(`unknown pin entry ${entry} in ${pinFile}`);
    }
    const doc = JSON.parse(raw) as {
      backbone?: { model?: string; revision?: string };
    };
    const model = requireField(doc.backbone?.model, "backbone.model", pinFile);
    const revision = requireField(doc.backbone?.revision, "backbone.revision", pinFile);
    return {
      version: revision.slice(0, 12),
      source_url: `https://huggingface.co/${model}`,
    };
  }

  if (pinFile.endsWith("generation/sources.json")) {
    if (entry !== "llama.cpp") {
      throw new Error(`unknown pin entry ${entry} in ${pinFile}`);
    }
    const doc = JSON.parse(raw) as {
      "llama.cpp"?: { revision?: string };
    };
    const revision = requireField(doc["llama.cpp"]?.revision, "llama.cpp.revision", pinFile);
    return {
      version: revision,
      source_url: `https://github.com/ggml-org/llama.cpp/tree/${revision}`,
      notice_vars: {
        "llama.cpp.revision": revision,
      },
    };
  }

  if (pinFile.endsWith("kingfisher/manifest.yaml")) {
    if (entry !== "kingfisher") {
      throw new Error(`unknown pin entry ${entry} in ${pinFile}`);
    }
    const doc = Bun.YAML.parse(raw) as {
      source?: { version?: string; repository?: string };
    };
    const version = requireField(doc.source?.version, "source.version", pinFile);
    const repository = requireField(doc.source?.repository, "source.repository", pinFile).replace(/\/+$/, "");
    return {
      version,
      source_url: `${repository}/tree/${version}/crates/kingfisher-rules/data/rules`,
    };
  }

  throw new Error(`unsupported pin file: ${pinFile}`);
}

function interpolateNoticeVars(text: string, vars: Record<string, string> | undefined, owner: string): string {
  const rendered = text.replace(/\{\{pin:([^}]+)\}\}/g, (_match, key: string) => {
    if (!vars || !(key in vars)) {
      throw new Error(`notice for ${owner} references unknown pin variable {{pin:${key}}}`);
    }
    return vars[key]!;
  });
  if (/\{\{pin:[^}]+\}\}/.test(rendered)) {
    throw new Error(`notice for ${owner} has unresolved pin placeholder`);
  }
  return rendered;
}

export function loadCatalog(opengrepArtifact: string, rootDir: string = ROOT): Catalog {
  const path = join(rootDir, "licensing", "bundled-binaries.yaml");
  const doc = Bun.YAML.parse(readText(path)) as { binaries: Array<RawCatalogBinary | CatalogArtifact> };
  if (!doc.binaries || !Array.isArray(doc.binaries)) {
    throw new Error(`${path}: missing binaries[]`);
  }
  return {
    binaries: doc.binaries.map((binary) => {
      if ("artifact" in binary) {
        return releasedBinary(binary, opengrepArtifact, rootDir);
      }
      if (binary.pin) {
        if (binary.version !== undefined || binary.source_url !== undefined || binary.source_path !== undefined) {
          throw new Error(
            `bundled-binaries.yaml entry ${binary.name} specifies both pin and explicit version/source — remove duplicated fields`,
          );
        }
        const resolved = resolvePin(binary.pin, rootDir);
        return {
          name: binary.name,
          version: resolved.version,
          license: binary.license,
          source_url: resolved.source_url,
          license_text_file: binary.license_text_file,
          notice_text_file: binary.notice_text_file,
          notice_vars: resolved.notice_vars,
        };
      }
      return {
        name: binary.name,
        version: binary.version ?? "",
        license: binary.license,
        source_url: binary.source_url,
        source_path: binary.source_path,
        license_text_file: binary.license_text_file,
        notice_text_file: binary.notice_text_file,
      };
    }),
  };
}

function releasedBinary(binary: CatalogArtifact, artifactDirectory: string, rootDir: string = ROOT): CatalogBinary {
  if (binary.name !== "opengrep" || binary.artifact !== "opengrep" ||
    Object.keys(binary).some((key) => key !== "name" && key !== "artifact")) {
    throw new Error(`unsupported or overridden artifact attribution: ${JSON.stringify(binary)}`);
  }
  const selected = Bun.YAML.parse(readText(join(rootDir, "lycaon/config/runtime/scanners/bundled-manifest.yaml"))) as {
    opengrep: { version: string; license: string };
  };
  const provenance = JSON.parse(readText(join(artifactDirectory, "provenance.json"))) as { version?: string };
  if (provenance.version !== selected.opengrep.version) {
    throw new Error(`Opengrep artifact version ${provenance.version} differs from selected release ${selected.opengrep.version}`);
  }
  return {
    name: binary.name,
    version: selected.opengrep.version,
    license: selected.opengrep.license,
    source_path: `engine-root/bundled/opengrep-${selected.opengrep.version}/opengrep-source.tar.gz`,
    artifact_notice_file: "NOTICES-opengrep.md",
    artifact_license_file: "LICENSE",
  };
}

export function loadRuleCatalog(rootDir: string = ROOT): RuleCatalog {
  const path = join(rootDir, "licensing", "bundled-rules.yaml");
  const doc = Bun.YAML.parse(readText(path)) as { rule_packs?: RawCatalogRulePack[] };
  if (!doc.rule_packs || !Array.isArray(doc.rule_packs)) {
    throw new Error(`${path}: missing rule_packs[]`);
  }
  return {
    rule_packs: doc.rule_packs.map((pack) => {
      if (pack.pin) {
        if (pack.version !== undefined || pack.source_url !== undefined) {
          throw new Error(
            `bundled-rules.yaml entry ${pack.name} specifies both pin and explicit version/source_url — remove duplicated fields`,
          );
        }
        const resolved = resolvePin(pack.pin, rootDir);
        return {
          name: pack.name,
          version: resolved.version,
          license: pack.license,
          source_url: resolved.source_url,
          license_text_file: pack.license_text_file,
          notice_text_file: pack.notice_text_file,
          notice_vars: resolved.notice_vars,
        };
      }
      return {
        name: pack.name,
        version: pack.version ?? "",
        license: pack.license,
        source_url: pack.source_url ?? "",
        license_text_file: pack.license_text_file,
        notice_text_file: pack.notice_text_file,
      };
    }),
  };
}

function applyOverride(pkg: string, license: string, overrides: GoOverride[]): string {
  if (license && license.toLowerCase() !== "unknown") return license;
  for (const o of overrides) {
    if (pkg === o.path_prefix || pkg.startsWith(o.path_prefix + "/")) {
      return o.license;
    }
  }
  return license;
}

function findSavedLicense(saveRoot: string, pkg: string): string | null {
  // Saved license directories mirror package import paths.
  const candidates = [
    join(saveRoot, pkg, "LICENSE"),
    join(saveRoot, pkg, "LICENSE.txt"),
    join(saveRoot, pkg, "LICENCE"),
  ];
  for (const c of candidates) {
    if (existsSync(c) && statSync(c).isFile()) return readText(c);
  }
  // Other license filenames are resolved within the same package directory.
  const dir = join(saveRoot, pkg);
  if (!existsSync(dir)) return null;
  try {
    for (const ent of readdirSync(dir)) {
      if (/^license/i.test(ent) && statSync(join(dir, ent)).isFile()) {
        return readText(join(dir, ent));
      }
    }
  } catch {
    // An unreadable directory provides no saved license text.
  }
  return null;
}

function matchingOverride(pkg: string, overrides: GoOverride[]): GoOverride | null {
  for (const o of overrides) {
    if (pkg === o.path_prefix || pkg.startsWith(o.path_prefix + "/")) {
      return o;
    }
  }
  return null;
}

function overrideTexts(pkg: string, license: string, override: GoOverride | null): { id: string; rel: string; text: string }[] {
  if (!override) return [];
  if (override.license_text_files) {
    const out: { id: string; rel: string; text: string }[] = [];
    for (const [id, rel] of Object.entries(override.license_text_files)) {
      const p = join(LICENSING, rel);
      if (!existsSync(p)) {
        throw new Error(`missing license text for Go module ${pkg}: ${rel} (${p})`);
      }
      out.push({ id, rel, text: readText(p) });
    }
    return out;
  }
  const rel = override.license_text_file ?? `texts/${license}.txt`;
  const p = join(LICENSING, rel);
  if (!existsSync(p)) {
    throw new Error(`missing license text for Go module ${pkg}: ${rel} (${p})`);
  }
  return [{ id: license, rel, text: readText(p) }];
}

export function renderGoSection(
  csvPath: string,
  saveRoot: string,
  overrides: GoOverride[],
): string {
  // Exact-row deduplication preserves distinct licenses for a shared module.
  const lines = [...new Set(readText(csvPath).split(/\r?\n/).filter(Boolean))];
  const entries: {
    pkg: string;
    url: string;
    license: string;
    savedText: string | null;
    override: GoOverride | null;
    extraTexts: { id: string; rel: string; text: string }[];
  }[] = [];
  const unknown: string[] = [];

  for (const line of lines) {
    // The middle URL field can contain commas.
    const firstComma = line.indexOf(",");
    const lastComma = line.lastIndexOf(",");
    if (firstComma < 0 || lastComma <= firstComma) continue;
    const pkg = line.slice(0, firstComma);
    const url = line.slice(firstComma + 1, lastComma);
    let license = line.slice(lastComma + 1).trim();
    if (pkg.startsWith("github.com/lycaon/lycaon")) continue;
    const override = matchingOverride(pkg, overrides);
    license = applyOverride(pkg, license, overrides);
    if (!license || license.toLowerCase() === "unknown") {
      unknown.push(pkg);
      continue;
    }
    const extraTexts = overrideTexts(pkg, license, override);
    const displayLicense =
      override?.license_text_files && Object.keys(override.license_text_files).length > 1
        ? Object.keys(override.license_text_files).join(", ")
        : license;
    entries.push({
      pkg,
      url,
      license: displayLicense,
      savedText: findSavedLicense(saveRoot, pkg),
      override,
      extraTexts,
    });
  }

  if (unknown.length > 0) {
    throw new Error(
      `unclassifiable Go licenses (classify via licensing/go-license-overrides.yaml or remove):\n  - ${unknown.join("\n  - ")}`,
    );
  }
  if (entries.length === 0) {
    throw new Error("Go license CSV produced no third-party entries");
  }

  entries.sort((a, b) => a.pkg.localeCompare(b.pkg));

  const out: string[] = [
    "## Go modules",
    "",
    "Production build graphs for every Go binary staged into the desktop artifact",
    "(`lycaon/cmd/lycaon`, `lycaon/cmd/pw-logs`), unioned.",
    "",
  ];
  const emittedOverrideFilesByPrefix = new Map<string, Set<string>>();
  for (const e of entries) {
    out.push(`### ${e.pkg}`);
    out.push("");
    out.push(`- License: ${e.license}`);
    if (e.url && e.url.toLowerCase() !== "unknown") {
      out.push(`- URL: ${e.url}`);
    }
    out.push("");
    if (e.savedText && e.savedText.trim()) {
      out.push("```");
      out.push(e.savedText.trimEnd());
      out.push("```");
      out.push("");
    }
    const prefixKey = e.override?.path_prefix ?? e.pkg;
    let emitted = emittedOverrideFilesByPrefix.get(prefixKey);
    if (!emitted) {
      emitted = new Set<string>();
      emittedOverrideFilesByPrefix.set(prefixKey, emitted);
    }
    for (const extra of e.extraTexts) {
      if (emitted.has(extra.rel)) continue;
      emitted.add(extra.rel);
      if (extra.text.trim()) {
        out.push("```");
        out.push(extra.text.trimEnd());
        out.push("```");
        out.push("");
      }
    }
  }
  return out.join("\n");
}

export function renderCratesFromJson(jsonPath: string, title: string, path: string): string {
  const raw = JSON.parse(readText(jsonPath)) as {
    licenses?: Array<{
      name?: string;
      id?: string;
      text?: string;
      used_by?: Array<{ crate?: { name?: string; version?: string } }>;
    }>;
  };
  const licenses = raw.licenses ?? [];
  if (licenses.length === 0) {
    throw new Error(`crates JSON empty: ${jsonPath}`);
  }
  const out: string[] = [
    `## Rust crates (${title})`,
    "",
    `Release-profile crates for \`${path}\`.`,
    "",
  ];
  for (const lic of licenses) {
    const id = lic.id ?? lic.name ?? "unknown";
    if (!id || id.toLowerCase() === "unknown") {
      throw new Error(`unclassifiable crate license in ${jsonPath}`);
    }
    out.push(`### License: ${id}`);
    out.push("");
    const used = (lic.used_by ?? [])
      .map((u) => {
        const n = u.crate?.name ?? "";
        const v = u.crate?.version ?? "";
        return v ? `${n} ${v}` : n;
      })
      .filter(Boolean)
      .sort();
    if (used.length > 0) {
      out.push("Used by:");
      out.push("");
      for (const u of used) out.push(`- ${u}`);
      out.push("");
    }
    if (lic.text && lic.text.trim()) {
      out.push("```");
      out.push(lic.text.trimEnd());
      out.push("```");
      out.push("");
    }
  }
  return out.join("\n");
}

// Fenced text is excluded from heading demotion.
function demoteHeadings(text: string, levels: number): string {
  const prefix = "#".repeat(levels);
  let fenced = false;
  return text
    .split("\n")
    .map((line) => {
      if (/^\s*(```|~~~)/.test(line)) {
        fenced = !fenced;
        return line;
      }
      return !fenced && /^#{1,6} /.test(line) ? prefix + line : line;
    })
    .join("\n");
}

function artifactNotice(binary: CatalogBinary, artifactDirectory: string): string {
  if (binary.name !== "opengrep" || binary.artifact_notice_file !== "NOTICES-opengrep.md") {
    throw new Error(`unsupported artifact notice for ${binary.name}`);
  }
  const notice = readText(join(artifactDirectory, binary.artifact_notice_file)).trimEnd();
  if (!notice.trim()) throw new Error("Opengrep artifact notice is empty");
  return demoteHeadings(notice, 3);
}

export function renderCatalog(catalog: Catalog, opengrepArtifact: string, rootDir: string = ROOT): string {
  const licensingDir = join(rootDir, "licensing");
  const out: string[] = [
    "## Bundled binaries and assets",
    "",
    "Third-party executables and binary assets shipped in the desktop artifact, staged by build scripts or compiled in with go:embed (not visible to Go/npm/crate manifests).",
    "",
  ];
  for (const b of catalog.binaries) {
    if (!b.name || !b.version || !b.license || Boolean(b.source_url) === Boolean(b.source_path)) {
      throw new Error(`bundled-binaries.yaml entry incomplete: ${JSON.stringify(b)}`);
    }
    if (b.source_path && (b.source_path === "." || posix.isAbsolute(b.source_path) || posix.normalize(b.source_path) !== b.source_path ||
      b.source_path.split("/").includes("..") || b.source_path.includes("\\"))) {
      throw new Error(`bundled source path must stay within application resources: ${b.source_path}`);
    }
    if (COPYLEFT.test(b.license)) {
      if (!b.license_text_file && !b.artifact_license_file) {
        throw new Error(
          `copyleft binary ${b.name} requires license_text_file and a source location`,
        );
      }
    }
    out.push(`### ${b.name} ${b.version}`);
    out.push("");
    out.push(`- License: ${b.license}`);
    out.push(b.source_path
      ? `- Corresponding source in application resources: \`${b.source_path}\``
      : `- Source: ${b.source_url}`);
    out.push("");
    for (const rel of [b.license_text_file, b.notice_text_file].filter(Boolean) as string[]) {
      const textPath = join(licensingDir, rel);
      if (!existsSync(textPath)) {
        throw new Error(`missing license text for ${b.name}: ${textPath}`);
      }
      const rawText = readText(textPath).trimEnd();
      const text = rel.endsWith(".md") ? interpolateNoticeVars(rawText, b.notice_vars, b.name) : rawText;
      if (rel.endsWith(".md")) {
        // Embedded notices retain their fences and nest beneath this heading.
        out.push(demoteHeadings(text, 3));
      } else {
        out.push("```");
        out.push(text);
        out.push("```");
      }
      out.push("");
    }
    if (b.artifact_license_file) {
      const license = readText(join(opengrepArtifact, b.artifact_license_file)).trimEnd();
      if (!license.trim()) throw new Error("Opengrep artifact license is empty");
      out.push("```", license, "```", "");
    }
    if (b.artifact_notice_file) {
      out.push(artifactNotice(b, opengrepArtifact), "");
    }
  }
  return out.join("\n");
}

export function renderRuleCatalog(catalog: RuleCatalog, rootDir: string = ROOT): string {
  const licensingDir = join(rootDir, "licensing");
  const out: string[] = [
    "## Bundled rule packs",
    "",
    "Third-party detection definitions copied into the desktop artifact.",
    "",
  ];
  for (const pack of catalog.rule_packs) {
    if (!pack.name || !pack.version || !pack.license || !pack.source_url || !pack.license_text_file) {
      throw new Error(`bundled-rules.yaml entry incomplete: ${JSON.stringify(pack)}`);
    }
    out.push(`### ${pack.name} ${pack.version}`);
    out.push("");
    out.push(`- License: ${pack.license}`);
    out.push(`- Source: ${pack.source_url}`);
    out.push("");
    for (const rel of [pack.license_text_file, pack.notice_text_file].filter(Boolean) as string[]) {
      const textPath = join(licensingDir, rel);
      if (!existsSync(textPath)) {
        throw new Error(`missing notice text for ${pack.name}: ${textPath}`);
      }
      const rawText = readText(textPath).trimEnd();
      const text = interpolateNoticeVars(rawText, pack.notice_vars, pack.name);
      out.push("```");
      out.push(text);
      out.push("```");
      out.push("");
    }
  }
  return out.join("\n");
}

function main(): void {
  const argv = process.argv.slice(2);
  const goCsv = argValue(argv, "--go-csv");
  const goSave = argValue(argv, "--go-save");
  const npmMd = argValue(argv, "--npm-md");
  const cratesJson = argValue(argv, "--crates-json");
  const documentCratesJson = argValue(argv, "--document-crates-json");
  const decideCratesJson = argValue(argv, "--decide-crates-json");
  const generationCratesJson = argValue(argv, "--generation-crates-json");
  const outPath = argValue(argv, "--out");
  const opengrepArtifact = argValue(argv, "--opengrep-artifact");
  if (!goCsv || !goSave || !npmMd || !cratesJson || !documentCratesJson || !decideCratesJson || !generationCratesJson || !outPath || !opengrepArtifact) {
    throw new Error(
      "usage: licenses-assemble.ts --go-csv p --go-save d --npm-md p --crates-json p --document-crates-json p --decide-crates-json p --generation-crates-json p --opengrep-artifact d --out p",
    );
  }

  const overrides = loadOverrides();
  const ruleCatalog = loadRuleCatalog();

  const header = [
    "# Third-party software notices",
    "",
    "This file is generated by `./task licenses:notices`. Do not edit by hand.",
    "It aggregates licenses for Go modules, Den npm packages, Tauri, document core, decision engine, and generation engine Rust crates,",
    "and bundled third-party binaries and rule packs shipped with Painted Wolf Code.",
    "",
    `Generated: ${new Date().toISOString()}`,
    "",
  ].join("\n");

  const goSection = renderGoSection(goCsv, goSave, overrides);
  const catalog = loadCatalog(opengrepArtifact);
  const body = [
    goSection,
    readText(npmMd).trimEnd(),
    demoteHeadings(readText(join(ROOT, "lycaon-den/THIRD_PARTY_NOTICES.md")).trimEnd(), 1),
    renderCratesFromJson(cratesJson, "Tauri", "lycaon-den/src-tauri"),
    renderCratesFromJson(documentCratesJson, "Document core", "lycaon/internal/documentcore/native"),
    renderCratesFromJson(decideCratesJson, "Decision engine", "lycaon/internal/decide/native"),
    renderCratesFromJson(generationCratesJson, "Generation engine", "lycaon/internal/generation/native"),
    renderCatalog(catalog, opengrepArtifact),
    renderRuleCatalog(ruleCatalog),
  ].join("\n\n");

  const doc = `${header}\n${body}\n`;

  for (const b of catalog.binaries) {
    if (!doc.includes(b.name)) {
      throw new Error(`assembled notices missing catalog entry ${b.name}`);
    }
  }

  for (const pack of ruleCatalog.rule_packs) {
    if (!doc.includes(pack.name)) {
      throw new Error(`assembled notices missing rule pack ${pack.name}`);
    }
  }

  // Section and size checks catch incomplete generation.
  if (doc.length < 8_000 || !doc.includes("## Go modules") || !doc.includes("## Den npm")) {
    throw new Error("assembled notices look trivial — generation incomplete");
  }

  mkdirSync(dirname(outPath), { recursive: true });
  writeFileSync(outPath, doc, "utf8");
  console.error(
    `licenses-assemble: wrote ${relative(ROOT, outPath)} (${doc.length} bytes, ${catalog.binaries.length} bundled binaries)`,
  );
}

if (import.meta.main) main();
