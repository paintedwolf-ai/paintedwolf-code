// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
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

type StockBackdropFixture = {
  light: string;
  dark: string;
};

/** Loads canonical stock light/dark backgrounds from the structured YAML theme units. */
function loadCanonicalStockBackgrounds(): StockBackdropFixture {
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

function loadSharedFixture(): StockBackdropFixture {
  const raw = JSON.parse(
    readFileSync(join(here, "stock-window-backdrop.fixture.json"), "utf8"),
  ) as StockBackdropFixture;
  return {
    light: raw.light.trim().toLowerCase(),
    dark: raw.dark.trim().toLowerCase(),
  };
}

/** Parses `index.html` with DOMParser and executes its inline boot script against the parsed DOM. */
function runIndexBootstrap(options: {
  store: Record<string, string>;
  prefersDark: boolean;
}) {
  const indexHtml = readFileSync(join(here, "../../../index.html"), "utf8");
  const doc = new DOMParser().parseFromString(indexHtml, "text/html");
  const bootScript = [...doc.querySelectorAll("script")]
    .map((el) => el.textContent ?? "")
    .find((src) => src.includes(BOOT_THEME_STORAGE_KEY));
  expect(bootScript, "index.html must include the inline boot theme script").toBeTruthy();

  const initialStyleCount = doc.head.querySelectorAll("style").length;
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

  const injectedStyles = [...doc.head.querySelectorAll("style")]
    .slice(initialStyleCount)
    .map((el) => el.textContent ?? "")
    .join("\n");

  return {
    doc,
    appearance: doc.documentElement.getAttribute("data-den-appearance"),
    colorScheme: doc.documentElement.style.colorScheme,
    injectedStyles,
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

  it("matches canonical YAML theme units, shared Rust/TS fixture, and runtime TS outputs", () => {
    const canonical = loadCanonicalStockBackgrounds();
    const shared = loadSharedFixture();
    expect(shared).toEqual(canonical);

    const canonicalLightRgb = parseBackdropHex(canonical.light)!;
    const canonicalDarkRgb = parseBackdropHex(canonical.dark)!;
    expect(canonicalLightRgb).not.toEqual(canonicalDarkRgb);

    expect(STOCK_LIGHT_BACKDROP_HEX.toLowerCase()).toBe(canonical.light);
    expect(STOCK_DARK_BACKDROP_HEX.toLowerCase()).toBe(canonical.dark);
    expect(stockBackdrop("light")).toEqual(canonicalLightRgb);
    expect(stockBackdrop("dark")).toEqual(canonicalDarkRgb);
    expect(backdropForTheme("dark", "#0b0b10")).toEqual({ r: 11, g: 11, b: 16 });
    expect(backdropForTheme("dark")).toEqual(canonicalDarkRgb);
    expect(backdropForTheme("light", "paper")).toEqual(canonicalLightRgb);
  });

  it("stamps appearance and replays custom memo through the parsed index.html boot script", () => {
    // 1. Cold-start with no memo leaves root unstamped so prefers-color-scheme rules apply.
    const coldDark = runIndexBootstrap({ store: {}, prefersDark: true });
    expect(coldDark.appearance).toBeNull();
    expect(coldDark.injectedStyles).toBe("");

    // 2. Explicit light override while OS prefers dark.
    const explicitLight = runIndexBootstrap({
      store: { [BOOT_THEME_STORAGE_KEY]: JSON.stringify({ mode: "light" }) },
      prefersDark: true,
    });
    expect(explicitLight.appearance).toBe("light");
    expect(explicitLight.colorScheme).toBe("light");

    // 3. Explicit dark override while OS prefers light.
    const explicitDark = runIndexBootstrap({
      store: { [BOOT_THEME_STORAGE_KEY]: JSON.stringify({ mode: "dark" }) },
      prefersDark: false,
    });
    expect(explicitDark.appearance).toBe("dark");
    expect(explicitDark.colorScheme).toBe("dark");

    // 4. Custom memo written by rememberBootPalette injects the scheme-scoped background token.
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
      expect(customDark.appearance).toBe("dark");
      expect(customDark.injectedStyles).toContain("--den-background:#0b0b10");
    } finally {
      clearBootPaletteForTests();
    }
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

  it.each([
    { usable: "light", palette: { light: "#faf4ed", dark: "invalid" } },
    { usable: "dark", palette: { light: undefined, dark: "#1a1b26" } },
  ] as const)("keeps the usable $usable side when the other side is unusable", async ({ usable, palette }) => {
    const canonical = loadCanonicalStockBackgrounds();
    syncWindowBackdrop("system", "light", palette);
    await vi.waitFor(() => expect(invoke).toHaveBeenCalledOnce());
    expect(invoke).toHaveBeenCalledWith("den_set_window_backdrop", {
      light: usable === "light" ? { r: 250, g: 244, b: 237 } : parseBackdropHex(canonical.light),
      dark: usable === "dark" ? { r: 26, g: 27, b: 38 } : parseBackdropHex(canonical.dark),
      scheme: "light",
      mode: "system",
    });
  });
});
