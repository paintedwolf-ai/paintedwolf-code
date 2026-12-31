// @vitest-environment jsdom
import { readSourceText } from "../test/stylesheet-source.ts";
/** Accessibility source invariants. */

import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { loadSourceCorpus } from "../test/source-corpus.ts";

const denSrc = join(import.meta.dirname, "..");
const denRoot = join(denSrc, "..");
const tauriSrc = join(denRoot, "src-tauri", "src");

function read(relFromSrc: string): string {
  return readSourceText(join(denSrc, relFromSrc), "utf8");
}

function readRepo(abs: string): string {
  return readSourceText(abs, "utf8");
}

function walkFiles(dir: string, pred: (p: string) => boolean): string[] {
  return loadSourceCorpus(dir).files.map((file) => file.path).filter(pred);
}

describe("macOS a11y forbidden preferredFont path", () => {
  it("Rust bridge and Den scale module never call preferredFont APIs", () => {
    const rust = walkFiles(tauriSrc, (p) => p.endsWith(".rs"))
      .map(readRepo)
      .join("\n");
    // Ignore comments when checking live calls.
    const rustCode = rust
      .split("\n")
      .filter((line) => !/^\s*\/\/|^\s*\/\*|^\s*\*/.test(line))
      .join("\n");
    expect(rustCode).not.toMatch(/preferredFont\s*\(/);
    expect(rustCode).not.toMatch(/NSAccessibilityPreferredTextAttributesChanged/);
    expect(rust).toMatch(/UIPreferredContentSizeCategoryName|PreferredContentSizeCategory/);

    const ts = read("platform/desktop/accessibility-text-size.ts");
    const tsCode = ts
      .split("\n")
      .filter((line) => !/^\s*\/\//.test(line))
      .join("\n");
    expect(tsCode).not.toMatch(/preferredFont/);
  });
});

describe("macOS a11y root + rem type scale", () => {
  it("every --text-den rung ends with rem", () => {
    const tw = read("tailwind.css");
    const rungs = [...tw.matchAll(/--text-den-[a-z]+:\s*([^;]+);/g)].map((m) => m[1]?.trim() ?? "");
    expect(rungs.length).toBeGreaterThan(0);
    for (const value of rungs) expect(value).toMatch(/^[\d.]+rem$/);
  });

  it("every CSS font size resolves through the Den type ladder", () => {
    const offenders: string[] = [];
    const files = walkFiles(denSrc, (p) => p.endsWith(".css"));
    // An empty sweep would pass this vacuously.
    expect(files.length).toBeGreaterThan(20);
    for (const file of files) {
      readSourceText(file, "utf8")
        .split("\n")
        .forEach((line, i) => {
          if (
            /font-size:/.test(line) &&
            !/font-size:\s*(?:var\(--text-den-[a-z]+\)|var\(--den-brand-label-size\)|inherit|calc\(14px\s*\*\s*var\(--den-text-scale\)\))\s*;/.test(line)
          ) {
            offenders.push(`${file.slice(denSrc.length + 1)}:${i + 1}`);
          }
        });
    }
    expect(offenders).toEqual([]);
  });
});

function cssRuleBodiesFor(css: string, selector: RegExp): string[] {
  const bodies: string[] = [];
  const stripped = css.replace(/\/\*[\s\S]*?\*\//g, "");
  const blockRe = /([^{}]+)\{([^{}]*)\}/g;
  for (const match of stripped.matchAll(blockRe)) {
    const sel = match[1]?.trim() ?? "";
    const body = match[2] ?? "";
    if (selector.test(sel)) bodies.push(body);
  }
  return bodies;
}

describe("macOS a11y transcript + live regions", () => {
  it("keeps transcript prose selectable (not user-select:none)", () => {
    const bubbles = read("styling/chrome/transcript.css");
    const md = read("markdown.css");
    const citations = read("citation-utilities.css");
    const expectSelectable = (css: string, sel: RegExp) => {
      const bodies = cssRuleBodiesFor(css, sel);
      expect(bodies.length).toBeGreaterThan(0);
      expect(bodies.some((b) => /user-select:\s*text/.test(b))).toBe(true);
      expect(bodies.some((b) => /user-select:\s*none/.test(b))).toBe(false);
    };
    expectSelectable(bubbles, /(?:^|,)\s*\.bubble--user\s*(?:,|$)/);
    expectSelectable(bubbles, /(?:^|,)\s*\.bubble--assistant\s*(?:,|$)/);
    expectSelectable(md, /(?:^|,)\s*\.markdown-body\s*(?:,|$)/);
    expectSelectable(md, /(?:^|,)\s*\.markdown-body\s+a\s*(?:,|$)/);
    expectSelectable(md, /(?:^|,)\s*\.markdown-body\s+\.den-source-path-link\s*(?:,|$)/);
    expectSelectable(citations, /(?:^|,)\s*\.den-source-path-link\s*(?:,|$)/);
    expectSelectable(citations, /(?:^|,)\s*\.den-source-url-link\s*(?:,|$)/);
  });
});

describe("macOS a11y modal handling", () => {
  it("declares dialog backdrops as registered modals", () => {
    const offenders = ["components", "files"].flatMap((dir) => walkFiles(
      join(denSrc, dir),
      (p) => p.endsWith(".tsx") && !p.includes(".test."),
    ))
      .filter((p) => /class="den-dialog-backdrop(?=["\s])/.test(readRepo(p)))
      .filter((p) => {
        const body = readRepo(p);
        const backdropCount = (body.match(/class="den-dialog-backdrop(?=["\s])/g) ?? []).length;
        const modalCount = (body.match(/aria-modal="true"/g) ?? []).length;
        const trapCount = (body.match(/create(?:Modal|OverlayScope)FocusTrap\(/g) ?? []).length;
        return modalCount < backdropCount || trapCount < backdropCount;
      })
      .map((p) => p.slice(denSrc.length + 1));

    expect(offenders).toEqual([]);
  });

  it("routes every aria-modal surface through shared focus control", () => {
    const offenders = walkFiles(
      denSrc,
      (p) => (p.endsWith(".tsx") || p.endsWith(".ts")) && !p.includes(".test."),
    )
      .filter((p) => readRepo(p).includes('aria-modal="true"'))
      .filter((p) => {
        const body = readRepo(p);
        const modalCount = (body.match(/aria-modal="true"/g) ?? []).length;
        const controlCount = (
          body.match(/create(?:Modal|OverlayScope)FocusTrap\(|activateFocusTrap\(|<DenOverlay\b/g) ?? []
        ).length;
        return controlCount < modalCount;
      })
      .map((p) => p.slice(denSrc.length + 1));

    expect(offenders).toEqual([]);
  });
});

describe("macOS a11y reduced motion", () => {
  it("honors prefers-reduced-motion for splash/drawer/scroll chrome", () => {
    const globalCss = read("global.css");
    const drawers = read("drawer-utilities.css");
    expect(globalCss).toMatch(/@media\s*\(prefers-reduced-motion:\s*reduce\)/);
    expect(globalCss).toMatch(/scroll-behavior:\s*auto/);
    expect(drawers).toMatch(/@media\s*\(prefers-reduced-motion:\s*reduce\)/);
  });
});
