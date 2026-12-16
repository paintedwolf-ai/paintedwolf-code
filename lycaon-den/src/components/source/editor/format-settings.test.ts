import { afterEach, describe, expect, it } from "vitest";
import type { FormatSettingsSource, FormatTool } from "../../../api/types.ts";
import { FORMAT_TOOL } from "../../../api/vocab.generated.ts";
import { formattersForPath, prettyLayoutCatalog } from "./codemirror-lang.ts";
import {
  declaredLineWidth,
  editorConfigSettings,
  isFormatConfigPath,
  rememberFormatConfigNames,
  resetFormatConfigNamesForTests,
} from "./format-settings.ts";

const source = (tool: FormatTool, config: string, line_width?: number): FormatSettingsSource => ({
  tool, configs: [config], settings: line_width ? { line_width } : {},
});

describe("declared line width", () => {
  it("takes the nearest configured formatter of the language", () => {
    const sources = [
      source("editorconfig", ".editorconfig", 120),
      source("prettier", ".prettierrc", 100),
      source("biome", "web/biome.json", 90),
    ];
    expect(declaredLineWidth(sources, formattersForPath("web/app.ts"))).toBe(90);
    expect(declaredLineWidth(sources.slice(0, 2), formattersForPath("web/app.ts"))).toBe(100);
  });

  it("resolves every language against all host tools regardless of discovery order", () => {
    const tools = Object.values(FORMAT_TOOL);
    const sources = tools.map((tool, index) => source(tool, "config", 80 + index));
    const width = (tool: FormatTool) => 80 + tools.indexOf(tool);
    const used = new Set<FormatTool>([FORMAT_TOOL.EDITORCONFIG]);
    for (const { ext } of prettyLayoutCatalog()) {
      const path = `example.${ext}`;
      const priority = formattersForPath(path);
      expect(new Set(priority).size, path).toBe(priority.length);
      expect(priority, path).not.toContain(FORMAT_TOOL.EDITORCONFIG);
      // The API reports every tool it finds, in catalog order. Unrelated
      // tools must never override this language's configuration or fallback.
      const fallback = sources.filter(({ tool }) => !priority.includes(tool));
      expect(declaredLineWidth(fallback, priority), path).toBe(width(FORMAT_TOOL.EDITORCONFIG));
      for (const tool of priority) {
        used.add(tool);
        const remaining = sources.filter((entry) => !priority.slice(0, priority.indexOf(tool)).includes(entry.tool));
        expect(declaredLineWidth(remaining.reverse(), priority), path).toBe(width(tool));
        const closer = sources.map((entry) => entry.tool === tool ? source(tool, "sub/config", 132) : entry);
        expect(declaredLineWidth(closer, priority), path).toBe(132);
      }
    }
    expect(used).toEqual(new Set(tools));
  });

  it("uses the language preference over wire order at equal depth", () => {
    const sources = [
      source(FORMAT_TOOL.PRETTIER, ".prettierrc", 80),
      source(FORMAT_TOOL.CLANG_FORMAT, ".clang-format", 90),
      source(FORMAT_TOOL.PHPCS, "phpcs.xml", 100),
      source(FORMAT_TOOL.CHECKSTYLE, "checkstyle.xml", 110),
    ];
    for (const order of [sources, sources.slice().reverse()]) {
      expect(declaredLineWidth(order, formattersForPath("main.php"))).toBe(100);
      expect(declaredLineWidth(order, formattersForPath("Main.java"))).toBe(110);
      expect(declaredLineWidth(order, formattersForPath("main.ts"))).toBe(80);
      expect(declaredLineWidth(order, formattersForPath("main.cpp"))).toBe(90);
    }
  });

  it("ignores formatters of other languages and falls back to EditorConfig", () => {
    const sources = [source("editorconfig", ".editorconfig", 120), source("rustfmt", "rustfmt.toml", 100)];
    expect(declaredLineWidth(sources, formattersForPath("main.go"))).toBe(120);
    expect(declaredLineWidth([source("prettier", ".prettierrc")], formattersForPath("a.ts"))).toBeUndefined();
    expect(declaredLineWidth(undefined, formattersForPath("a.ts"))).toBeUndefined();
  });

  it("reads EditorConfig's own entry", () => {
    expect(editorConfigSettings([source("rustfmt", "rustfmt.toml", 100), source("editorconfig", ".editorconfig", 99)]))
      .toEqual({ line_width: 99 });
  });
});

describe("format configuration paths", () => {
  afterEach(resetFormatConfigNamesForTests);

  it("watches EditorConfig before the host names its files, then every name it reads", () => {
    expect(isFormatConfigPath("p", "pkg/.editorconfig")).toBe(true);
    expect(isFormatConfigPath("p", "pkg/.prettierrc")).toBe(false);
    rememberFormatConfigNames("p", [".editorconfig", ".prettierrc", "pyproject.toml"]);
    expect(isFormatConfigPath("p", "pkg/.prettierrc")).toBe(true);
    expect(isFormatConfigPath("p", "pyproject.toml")).toBe(true);
    expect(isFormatConfigPath("p", "pkg/prettierrc")).toBe(false);
    expect(isFormatConfigPath("other", "pkg/.prettierrc")).toBe(false);
    expect(isFormatConfigPath("p", undefined)).toBe(false);
  });
});
