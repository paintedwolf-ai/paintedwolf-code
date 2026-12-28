// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { parse as parseCss, type AtRule, type ChildNode, type Declaration, type Rule } from "postcss";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { parse as parseYaml } from "yaml";
import type { ContributionTheme } from "../../api/types.ts";
import {
  BOOT_THEME_STORAGE_KEY,
  clearBootPaletteForTests,
  rememberBootPalette,
} from "../../contributions/boot-theme-cache.ts";

const invoke = vi.fn(async () => undefined);

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invoke(...(args as [])),
}));

vi.mock("../runtime.ts", () => ({
  isTauriRuntime: () => true,
}));

import {
  STOCK_DARK_BACKDROP_HEX,
  STOCK_LIGHT_BACKDROP_HEX,
  backdropForTheme,
  parseBackdropHex,
  stockBackdrop,
  syncWindowBackdrop,
} from "./window-backdrop.ts";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = join(here, "../../../..");
const stockThemesDir = join(
  repoRoot,
  "lycaon/config/packs/painted-wolf/platform/contributions/themes",
);

type StockThemeUnit = {
  appearance?: unknown;
  tokens?: { background?: unknown };
};

/** Loads canonical stock light/dark backgrounds from the structured YAML theme units. */
function loadCanonicalStockBackgrounds(): { light: string; dark: string } {
  const readTheme = (filename: string, expectedAppearance: "light" | "dark"): string => {
    const parsed = parseYaml(readFileSync(join(stockThemesDir, filename), "utf8")) as StockThemeUnit;
    if (parsed?.appearance !== expectedAppearance) {
      throw new Error(`Expected ${filename} appearance to be ${expectedAppearance}`);
    }
    const bg = parsed?.tokens?.background;
    if (typeof bg !== "string" || !parseBackdropHex(bg)) {
      throw new Error(`Missing valid tokens.background in ${filename}`);
    }
    return bg.trim().toLowerCase();
  };
  return {
    light: readTheme("daylight.yaml", "light"),
    dark: readTheme("charcoal.yaml", "dark"),
  };
}

/**
 * Evaluates stylesheets parsed via PostCSS against a live DOM element in cascade order
 * (last matching declaration wins) and resolves `var(--den-background, <fallback>)`.
 */
function resolveCascadedBackground(
  stylesheets: readonly string[],
  element: Element,
  options: { prefersDark: boolean },
): string | null {
  let backgroundValue: string | null = null;
  let denBackgroundVar: string | null = null;

  const rootEl = element.ownerDocument.documentElement;
  const applyRule = (rule: Rule) => {
    const selectors = rule.selectors ?? [rule.selector];
    const matchesElement = selectors.some((sel) => safeMatches(element, sel));
    const matchesRoot = selectors.some((sel) => safeMatches(rootEl, sel));
    if (!matchesElement && !matchesRoot) return;
    rule.walkDecls((decl: Declaration) => {
      const prop = decl.prop.toLowerCase();
      if (prop === "--den-background" && (matchesElement || matchesRoot)) {
        denBackgroundVar = decl.value.trim();
      }
      if ((prop === "background" || prop === "background-color") && matchesElement) {
        backgroundValue = decl.value.trim();
      }
    });
  };

  const mediaMatches = (atRule: AtRule): boolean => {
    const params = atRule.params.replace(/\s+/g, " ").trim().toLowerCase();
    if (params === "(prefers-color-scheme: dark)") return options.prefersDark;
    if (params === "(prefers-color-scheme: light)") return !options.prefersDark;
    return false;
  };

  const walkNodes = (nodes: readonly ChildNode[]) => {
    for (const node of nodes) {
      if (node.type === "rule") {
        applyRule(node);
      } else if (node.type === "atrule" && node.name.toLowerCase() === "media" && mediaMatches(node)) {
        walkNodes(node.nodes ?? []);
      }
    }
  };

  for (const css of stylesheets) {
    const ast = parseCss(css);
    walkNodes(ast.nodes);
  }

  if (!backgroundValue) return null;
  return resolveCssVar(backgroundValue, denBackgroundVar);
}

function safeMatches(element: Element, selector: string): boolean {
  try {
    return element.matches(selector);
  } catch {
    return false;
  }
}

function resolveCssVar(value: string, denBackground: string | null): string {
  const trimmed = value.trim();
  if (!trimmed.startsWith("var(") || !trimmed.endsWith(")")) {
    return trimmed.toLowerCase();
  }
  const inner = trimmed.slice(4, -1).trim();
  const comma = inner.indexOf(",");
  const varName = (comma === -1 ? inner : inner.slice(0, comma)).trim();
  const fallback = comma === -1 ? null : inner.slice(comma + 1).trim();
  if (varName === "--den-background" && denBackground) {
    return denBackground.trim().toLowerCase();
  }
  return (fallback ?? trimmed).toLowerCase();
}

/** Parses `index.html` with DOMParser, executes its inline boot script, and returns live DOM + stylesheets. */
function runIndexBootstrap(options: {
  store: Record<string, string>;
  prefersDark: boolean;
  extraStylesheets?: readonly string[];
}) {
  const indexHtml = readFileSync(join(here, "../../../index.html"), "utf8");
  const doc = new DOMParser().parseFromString(indexHtml, "text/html");
  const bootScript = [...doc.querySelectorAll("script")]
    .map((el) => el.textContent ?? "")
    .find((src) => src.includes(BOOT_THEME_STORAGE_KEY));
  expect(bootScript, "index.html must include the inline boot theme script").toBeTruthy();

  const fakeWindow = {
    matchMedia: (query: string) => ({
      matches: query.includes("dark") && options.prefersDark,
    }),
  };
  const fakeStorage = {
    getItem: (key: string) => options.store[key] ?? null,
  };
  // Production bootstrap runs inline in index.html before the module bundle loads.
  // eslint-disable-next-line @typescript-eslint/no-implied-eval
  new Function("window", "document", "localStorage", bootScript!)(
    fakeWindow,
    doc,
    fakeStorage,
  );

  const stylesheets = [
    ...[...doc.querySelectorAll("style")].map((el) => el.textContent ?? ""),
    ...(options.extraStylesheets ?? []),
  ];
  const fallbackEl = doc.getElementById("den-boot-fallback");
  expect(fallbackEl, "index.html must render #den-boot-fallback").not.toBeNull();

  return {
    doc,
    stylesheets,
    htmlBackdrop: resolveCascadedBackground(stylesheets, doc.documentElement, options),
    bodyBackdrop: resolveCascadedBackground(stylesheets, doc.body, options),
    fallbackBackdrop: resolveCascadedBackground(stylesheets, fallbackEl!, options),
  };
}

describe("backdrop hex", () => {
  it("parses theme tokens and rejects junk or non-opaque alpha", () => {
    expect(parseBackdropHex("#1a1b26")).toEqual({ r: 26, g: 27, b: 38 });
    expect(parseBackdropHex("  #191817  ")).toEqual({ r: 25, g: 24, b: 23 });
    expect(parseBackdropHex("191817")).toBeNull();
    expect(parseBackdropHex("#fff")).toBeNull();
    expect(parseBackdropHex("#faf4edff")).toBeNull();
    expect(parseBackdropHex("#ffffff80")).toBeNull();
  });

  it("matches canonical YAML theme units and generated tokens across runtime TS outputs", () => {
    const canonical = loadCanonicalStockBackgrounds();
    const canonicalLightRgb = parseBackdropHex(canonical.light)!;
    const canonicalDarkRgb = parseBackdropHex(canonical.dark)!;
    expect(canonicalLightRgb).not.toEqual(canonicalDarkRgb);

    // Cross-check generated tokens.generated.css via PostCSS AST (no regex).
    const tokensCss = readFileSync(join(here, "../../tokens.generated.css"), "utf8");
    const lightDoc = new DOMParser().parseFromString('<html data-den-appearance="light"></html>', "text/html");
    const darkDoc = new DOMParser().parseFromString('<html data-den-appearance="dark"></html>', "text/html");
    const generatedLight = resolveCascadedBackground(
      [tokensCss, "html { background: var(--den-background); }"],
      lightDoc.documentElement,
      { prefersDark: false },
    );
    const generatedDark = resolveCascadedBackground(
      [tokensCss, "html { background: var(--den-background); }"],
      darkDoc.documentElement,
      { prefersDark: true },
    );
    expect(generatedLight).toBe(canonical.light);
    expect(generatedDark).toBe(canonical.dark);

    // Runtime TS constants and scheme-resolved fallbacks match canonical structured tokens.
    expect(STOCK_LIGHT_BACKDROP_HEX.toLowerCase()).toBe(canonical.light);
    expect(STOCK_DARK_BACKDROP_HEX.toLowerCase()).toBe(canonical.dark);
    expect(stockBackdrop("light")).toEqual(canonicalLightRgb);
    expect(stockBackdrop("dark")).toEqual(canonicalDarkRgb);
    expect(backdropForTheme("dark", "#0b0b10")).toEqual({ r: 11, g: 11, b: 16 });
    expect(backdropForTheme("dark")).toEqual(canonicalDarkRgb);
    expect(backdropForTheme("light", "paper")).toEqual(canonicalLightRgb);
  });

  it("exercises parsed index.html bootstrap across system dark, system light, and explicit overrides", () => {
    const canonical = loadCanonicalStockBackgrounds();

    // 1. Cold-start system light (no memo, prefers-color-scheme: light).
    const sysLight = runIndexBootstrap({ store: {}, prefersDark: false });
    expect(sysLight.doc.documentElement.getAttribute("data-den-appearance")).toBeNull();
    expect(sysLight.htmlBackdrop).toBe(canonical.light);
    expect(sysLight.bodyBackdrop).toBe(canonical.light);
    expect(sysLight.fallbackBackdrop).toBe(canonical.light);

    // 2. Cold-start system dark (no memo, prefers-color-scheme: dark).
    const sysDark = runIndexBootstrap({ store: {}, prefersDark: true });
    expect(sysDark.doc.documentElement.getAttribute("data-den-appearance")).toBeNull();
    expect(sysDark.htmlBackdrop).toBe(canonical.dark);
    expect(sysDark.bodyBackdrop).toBe(canonical.dark);
    expect(sysDark.fallbackBackdrop).toBe(canonical.dark);

    // 3. Explicit light override while OS prefers dark.
    const explicitLight = runIndexBootstrap({
      store: { [BOOT_THEME_STORAGE_KEY]: JSON.stringify({ mode: "light" }) },
      prefersDark: true,
    });
    expect(explicitLight.doc.documentElement.getAttribute("data-den-appearance")).toBe("light");
    expect(explicitLight.htmlBackdrop).toBe(canonical.light);
    expect(explicitLight.bodyBackdrop).toBe(canonical.light);
    expect(explicitLight.fallbackBackdrop).toBe(canonical.light);

    // 4. Explicit dark override while OS prefers light.
    const explicitDark = runIndexBootstrap({
      store: { [BOOT_THEME_STORAGE_KEY]: JSON.stringify({ mode: "dark" }) },
      prefersDark: false,
    });
    expect(explicitDark.doc.documentElement.getAttribute("data-den-appearance")).toBe("dark");
    expect(explicitDark.htmlBackdrop).toBe(canonical.dark);
    expect(explicitDark.bodyBackdrop).toBe(canonical.dark);
    expect(explicitDark.fallbackBackdrop).toBe(canonical.dark);

    // 5. Explicit custom memo background (written by real rememberBootPalette) overrides stock fallback.
    try {
      const customTheme: ContributionTheme = {
        id: "acme/kit:nightshade",
        name: "Nightshade",
        appearance: "dark",
        tokens: { background: "#0b0b10", text: "#e4e2df" },
        syntax: {},
        icon_stroke: { weight: 1, cap: "round", join: "round" },
        window_colors: { main: "#a85830", anchors: ["#a85830", "#779933"], hue_spread: 24, chroma_min: 0.04, chroma_max: 0.16 },
        agent_colors: { main: "#6e7689", lightness_step: 0.1, chroma: 0.025 },
        logomark: "shown",
      };
      rememberBootPalette("dark", { light: null, dark: customTheme });
      const rawMemo = localStorage.getItem(BOOT_THEME_STORAGE_KEY);
      expect(rawMemo).toBeTruthy();
      const customDark = runIndexBootstrap({
        store: { [BOOT_THEME_STORAGE_KEY]: rawMemo! },
        prefersDark: false,
      });
      expect(customDark.htmlBackdrop).toBe("#0b0b10");
      expect(customDark.bodyBackdrop).toBe("#0b0b10");
      expect(customDark.fallbackBackdrop).toBe("#0b0b10");
    } finally {
      clearBootPaletteForTests();
    }
  });

  it("detects a later conflicting CSS override rather than passing on an earlier rule", () => {
    const canonical = loadCanonicalStockBackgrounds();
    const overridden = runIndexBootstrap({
      store: { [BOOT_THEME_STORAGE_KEY]: JSON.stringify({ mode: "dark" }) },
      prefersDark: true,
      extraStylesheets: ['html[data-den-appearance="dark"] { background: #123456; }'],
    });
    expect(overridden.htmlBackdrop).toBe("#123456");
    expect(overridden.htmlBackdrop).not.toBe(canonical.dark);
  });
});

describe("syncWindowBackdrop", () => {
  beforeEach(() => {
    invoke.mockClear();
  });

  afterEach(() => {
    invoke.mockReset();
    invoke.mockResolvedValue(undefined);
  });

  it("pushes both scheme paints and the active mode atomically", async () => {
    syncWindowBackdrop("system", "dark", {
      light: "#faf4ed",
      dark: "#1a1b26",
    });
    await vi.waitFor(() => expect(invoke).toHaveBeenCalledOnce());
    expect(invoke).toHaveBeenCalledWith("den_set_window_backdrop", {
      light: { r: 250, g: 244, b: 237 },
      dark: { r: 26, g: 27, b: 38 },
      scheme: "dark",
      mode: "system",
    });
  });

  it("resolves stock light and dark fallbacks independently when palette values are absent or invalid", async () => {
    const canonical = loadCanonicalStockBackgrounds();
    const canonicalLightRgb = parseBackdropHex(canonical.light)!;
    const canonicalDarkRgb = parseBackdropHex(canonical.dark)!;

    syncWindowBackdrop("system", "light", { light: "invalid", dark: undefined });
    await vi.waitFor(() => expect(invoke).toHaveBeenCalledOnce());
    expect(invoke).toHaveBeenCalledWith("den_set_window_backdrop", {
      light: canonicalLightRgb,
      dark: canonicalDarkRgb,
      scheme: "light",
      mode: "system",
    });
  });
});
