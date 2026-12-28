import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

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
  type BackdropRgb,
} from "./window-backdrop.ts";

const here = dirname(fileURLToPath(import.meta.url));

/** Parses `--den-background` from a specific generated scheme selector block in `tokens.generated.css`. */
function extractGeneratedThemeBackground(css: string, scheme: "light" | "dark"): string {
  const re = new RegExp(
    `:root\\[data-den-appearance="${scheme}"\\]\\s*\\{[^}]*?--den-background:\\s*(#[0-9a-fA-F]{6})\\s*;`,
  );
  const match = re.exec(css);
  if (!match?.[1]) {
    throw new Error(`Missing --den-background for ${scheme} in tokens.generated.css`);
  }
  return match[1].toLowerCase();
}

/** Parses a Rust `const <NAME>: Color = Color(r, g, b, a);` declaration from non-test source only. */
function extractNativeStockColor(rustSource: string, constName: string): BackdropRgb {
  const prodOnly = rustSource.split("#[cfg(test)]")[0] ?? "";
  const re = new RegExp(
    `const\\s+${constName}\\s*:\\s*Color\\s*=\\s*Color\\(\\s*(0x[0-9a-fA-F]+|\\d+)\\s*,\\s*(0x[0-9a-fA-F]+|\\d+)\\s*,\\s*(0x[0-9a-fA-F]+|\\d+)\\s*,\\s*(0x[0-9a-fA-F]+|\\d+)\\s*\\)`,
  );
  const match = re.exec(prodOnly);
  if (!match?.[1] || !match[2] || !match[3]) {
    throw new Error(`Missing production ${constName} Color constant in window_backdrop.rs`);
  }
  return {
    r: Number(match[1]),
    g: Number(match[2]),
    b: Number(match[3]),
  };
}

/** Extracts the `<style>` sheet from `index.html` and verifies each bootstrap selector's background hex. */
function extractIndexBootstrapBackdrops(indexHtml: string): {
  lightHtml: string;
  lightBody: string;
  lightFallback: string;
  darkStamped: string;
  darkMedia: string;
} {
  const styleMatch = /<style>([\s\S]*?)<\/style>/.exec(indexHtml);
  if (!styleMatch?.[1]) throw new Error("Missing <style> block in index.html");
  const css = styleMatch[1];

  const matchOne = (re: RegExp, label: string): string => {
    const m = re.exec(css);
    if (!m?.[1]) throw new Error(`Missing bootstrap background rule for ${label} in index.html`);
    return m[1].toLowerCase();
  };

  return {
    lightHtml: matchOne(/\bhtml\s*\{[^}]*?\bbackground:\s*var\(--den-background,\s*(#[0-9a-fA-F]{6})\)\s*;/, "html light"),
    lightBody: matchOne(/\bbody\s*\{[^}]*?\bbackground:\s*var\(--den-background,\s*(#[0-9a-fA-F]{6})\)\s*;/, "body light"),
    lightFallback: matchOne(/#den-boot-fallback\s*\{[^}]*?\bbackground:\s*var\(--den-background,\s*(#[0-9a-fA-F]{6})\)\s*;/, "#den-boot-fallback light"),
    darkStamped: matchOne(/html\[data-den-appearance="dark"\][^{]*\{[^}]*?\bbackground:\s*var\(--den-background,\s*(#[0-9a-fA-F]{6})\)\s*;/, "stamped dark"),
    darkMedia: matchOne(/@media\s*\(prefers-color-scheme:\s*dark\)\s*\{[\s\S]*?html:not\(\[data-den-appearance\]\)[^{]*\{[^}]*?\bbackground:\s*(#[0-9a-fA-F]{6})\s*;/, "media dark"),
  };
}

describe("backdrop hex", () => {
  it("parses theme tokens and rejects junk", () => {
    expect(parseBackdropHex("#1a1b26")).toEqual({ r: 26, g: 27, b: 38 });
    expect(parseBackdropHex("  #191817  ")).toEqual({ r: 25, g: 24, b: 23 });
    expect(parseBackdropHex("191817")).toBeNull();
    expect(parseBackdropHex("#fff")).toBeNull();
    expect(parseBackdropHex("#faf4edff")).toBeNull();
    expect(parseBackdropHex("#ffffff80")).toBeNull();
  });

  it("matches independent generated stock theme tokens across runtime TS, index.html bootstrap, and native Rust", () => {
    const tokensCss = readFileSync(join(here, "../../tokens.generated.css"), "utf8");
    const indexHtml = readFileSync(join(here, "../../../index.html"), "utf8");
    const rust = readFileSync(
      join(here, "../../../src-tauri/src/windows/window_backdrop.rs"),
      "utf8",
    );

    const canonicalLightHex = extractGeneratedThemeBackground(tokensCss, "light");
    const canonicalDarkHex = extractGeneratedThemeBackground(tokensCss, "dark");
    const canonicalLightRgb = parseBackdropHex(canonicalLightHex)!;
    const canonicalDarkRgb = parseBackdropHex(canonicalDarkHex)!;
    expect(canonicalLightRgb).not.toEqual(canonicalDarkRgb);

    // 1. TS runtime constants and scheme-resolved fallbacks match independent canonical values (not self-referential).
    expect(STOCK_LIGHT_BACKDROP_HEX.toLowerCase()).toBe(canonicalLightHex);
    expect(STOCK_DARK_BACKDROP_HEX.toLowerCase()).toBe(canonicalDarkHex);
    expect(stockBackdrop("light")).toEqual(canonicalLightRgb);
    expect(stockBackdrop("dark")).toEqual(canonicalDarkRgb);
    expect(backdropForTheme("dark", "#0b0b10")).toEqual({ r: 11, g: 11, b: 16 });
    expect(backdropForTheme("dark")).toEqual(canonicalDarkRgb);
    expect(backdropForTheme("light", "paper")).toEqual(canonicalLightRgb);

    // 2. Web light/dark bootstrap rules in index.html match canonical light and dark values in every selector.
    const boot = extractIndexBootstrapBackdrops(indexHtml);
    expect(boot.lightHtml).toBe(canonicalLightHex);
    expect(boot.lightBody).toBe(canonicalLightHex);
    expect(boot.lightFallback).toBe(canonicalLightHex);
    expect(boot.darkStamped).toBe(canonicalDarkHex);
    expect(boot.darkMedia).toBe(canonicalDarkHex);

    // 3. Native Rust production constants (excluding #[cfg(test)]) match canonical RGBs.
    expect(extractNativeStockColor(rust, "LIGHT_BACKGROUND")).toEqual(canonicalLightRgb);
    expect(extractNativeStockColor(rust, "DARK_BACKGROUND")).toEqual(canonicalDarkRgb);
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
    const tokensCss = readFileSync(join(here, "../../tokens.generated.css"), "utf8");
    const canonicalLightRgb = parseBackdropHex(extractGeneratedThemeBackground(tokensCss, "light"))!;
    const canonicalDarkRgb = parseBackdropHex(extractGeneratedThemeBackground(tokensCss, "dark"))!;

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
