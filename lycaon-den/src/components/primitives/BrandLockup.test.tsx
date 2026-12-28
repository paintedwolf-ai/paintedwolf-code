// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { render } from "@solidjs/testing-library";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { BrandLockup } from "./BrandLockup.tsx";
import { STOCK_FRAME } from "../../contributions/stock-frame.generated.ts";
import { adjustedTokens } from "../../contributions/theme-adjustments.ts";
import {
  applyTheme,
  clearTheme,
  STOCK_DARK_THEME,
  STOCK_LIGHT_THEME,
} from "../../contributions/theme-application.ts";
import { contrastRatio, parseHexColor } from "../../contributions/theme-color.ts";

const BRANDING_CSS = readFileSync(
  join(dirname(fileURLToPath(import.meta.url)), "..", "..", "styling", "chrome", "branding.css"),
  "utf8",
);

function parseVarExpr(expr: string): { name: string; fallback?: string } | null {
  const trimmed = expr.trim();
  if (!trimmed.startsWith("var(") || !trimmed.endsWith(")")) return null;
  const inner = trimmed.slice(4, -1);
  let depth = 0;
  let comma = -1;
  for (let i = 0; i < inner.length; i += 1) {
    const ch = inner[i];
    if (ch === "(") depth += 1;
    else if (ch === ")") depth -= 1;
    else if (ch === "," && depth === 0) {
      comma = i;
      break;
    }
  }
  if (comma === -1) return { name: inner.trim() };
  return { name: inner.slice(0, comma).trim(), fallback: inner.slice(comma + 1).trim() };
}

function resolveCssValue(element: Element, raw: string, depth = 0): string {
  if (depth > 8) return raw.trim();
  const parsed = parseVarExpr(raw);
  if (!parsed) return raw.trim();
  const value = getComputedStyle(element).getPropertyValue(parsed.name).trim();
  if (value) return resolveCssValue(element, value, depth + 1);
  return parsed.fallback ? resolveCssValue(element, parsed.fallback, depth + 1) : "";
}

function matchedCssFill(element: Element): string {
  const inline = (element as SVGElement).style?.fill?.trim();
  if (inline) return inline;
  let matched = "";
  for (const sheet of Array.from(document.styleSheets)) {
    let rules: CSSRuleList;
    try {
      rules = sheet.cssRules;
    } catch {
      continue;
    }
    for (const rule of Array.from(rules)) {
      if ("selectorText" in rule && "style" in rule) {
        const styleRule = rule as CSSStyleRule;
        const fill = styleRule.style.getPropertyValue("fill").trim();
        if (fill && element.matches(styleRule.selectorText)) {
          matched = fill;
        }
      }
    }
  }
  return matched;
}

function effectiveFill(element: Element): string {
  for (let node: Element | null = element; node; node = node.parentElement) {
    const styled = matchedCssFill(node);
    if (styled) return resolveCssValue(element, styled);
    const attr = node.getAttribute("fill")?.trim();
    if (attr) return resolveCssValue(element, attr);
    if (node.tagName.toLowerCase() === "svg") break;
  }
  return "";
}

describe("BrandLockup mounted surface and visibility", () => {
  let styleEl: HTMLStyleElement | undefined;

  afterEach(() => {
    clearTheme();
    styleEl?.remove();
    styleEl = undefined;
  });

  it("renders legible effective plate and bar colors across distinct themes/overrides and hides via visibility without display:none", () => {
    styleEl = document.createElement("style");
    styleEl.textContent = BRANDING_CSS;
    document.head.appendChild(styleEl);

    const daylight = STOCK_FRAME.themes.find((t) => t.id === STOCK_LIGHT_THEME)!;
    const midnight = STOCK_FRAME.themes.find((t) => t.id === STOCK_DARK_THEME)!;
    const { container } = render(() => <BrandLockup />);
    const lockup = container.querySelector(".den-brand-lockup")!;
    const glyph = container.querySelector(".den-brand-lockup__glyph")!;
    const svg = container.querySelector("svg")!;
    const plate = svg.querySelector(":scope > rect")!;
    const bars = Array.from(svg.querySelectorAll("g > rect"));
    expect(lockup).toBeTruthy();
    expect(glyph).toBeTruthy();
    expect(plate).toBeTruthy();
    expect(bars.length).toBeGreaterThanOrEqual(4);

    // Configuration 1: Daylight with a dark system accent override.
    const darkAccent = { accent: "#1e3a5f", increaseContrast: false };
    const daylightAdjusted = adjustedTokens(daylight.tokens, darkAccent);
    applyTheme({ ...daylight, logomark: "shown" }, document.documentElement, darkAccent);

    const expectedDaylightMark = daylightAdjusted["brand-glyph-mark"]!;
    expect(getComputedStyle(lockup).getPropertyValue("--den-brand-glyph-mark").trim()).toBe(
      expectedDaylightMark,
    );
    const plateColor1 = effectiveFill(plate);
    expect(plateColor1).toBe(daylightAdjusted["brand-field"] ?? daylight.tokens["brand-field"]);
    for (const bar of bars) {
      const barColor = effectiveFill(bar);
      expect(barColor).toBe(expectedDaylightMark);
      expect(
        contrastRatio(parseHexColor(barColor)!, parseHexColor(plateColor1)!, parseHexColor(plateColor1)!),
      ).toBeGreaterThanOrEqual(3);
    }

    // Configuration 2: Stock Midnight without system accent override (falls back to accent-signal).
    applyTheme({ ...midnight, logomark: "shown" }, document.documentElement);
    expect(getComputedStyle(lockup).getPropertyValue("--den-brand-glyph-mark").trim()).toBe("");
    const plateColor2 = effectiveFill(plate);
    expect(plateColor2).toBe(midnight.tokens["brand-field"]);
    for (const bar of bars) {
      const barColor = effectiveFill(bar);
      expect(barColor).toBe(midnight.tokens["accent-signal"]);
      expect(
        contrastRatio(parseHexColor(barColor)!, parseHexColor(plateColor2)!, parseHexColor(plateColor2)!),
      ).toBeGreaterThanOrEqual(3);
    }

    // Visibility toggle preserves layout (visibility: hidden, never display: none).
    expect(getComputedStyle(glyph).visibility).not.toBe("hidden");
    expect(getComputedStyle(glyph).display).not.toBe("none");

    applyTheme({ ...daylight, logomark: "hidden" });
    expect(getComputedStyle(glyph).visibility).toBe("hidden");
    expect(getComputedStyle(svg).visibility).toBe("hidden");
    expect(getComputedStyle(glyph).display).not.toBe("none");
    expect(getComputedStyle(svg).display).not.toBe("none");
  });
});
