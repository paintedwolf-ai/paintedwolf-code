import { describe, expect, it } from "vitest";
import { STOCK_FRAME } from "./stock-frame.generated.ts";
import { STOCK_LIGHT_THEME } from "./theme-application.ts";
import { adjustedTokens, NO_SYSTEM_ADJUSTMENTS } from "./theme-adjustments.ts";
import { contrastRatio, parseHexColor } from "./theme-color.ts";

const DAYLIGHT = {
  background: "#ffffff",
  shadow: "#1c1b1a",
  text: "#1c1b1a",
  "text-muted": "#6e6c67",
  border: "#d3d2cf",
  accent: "#b85c38",
  "accent-text": "#9d4e2b",
};

const ratioOnPage = (value: string | undefined) => {
  const page = parseHexColor(DAYLIGHT.background)!;
  return contrastRatio(parseHexColor(value ?? "")!, page, page);
};

describe("system theme adjustments", () => {
  it("leaves the theme as authored without adjustments", () => {
    expect(adjustedTokens(DAYLIGHT, NO_SYSTEM_ADJUSTMENTS)).toEqual({});
  });

  it("rebuilds the accent family from the chosen system accent", () => {
    const out = adjustedTokens(DAYLIGHT, { accent: "#007aff", increaseContrast: false });
    expect(out.accent).toBe("#007aff");
    expect(out["accent-warm"]).toBe("#007aff");
    // Deepened toward shadow, as the theme compiler derives accent-hover.
    expect(out["accent-hover"]).toBe("#036fe4");
    // Dark ink out-contrasts white on system blue, as the compiler would choose.
    expect(out["on-accent"]).toBe("#141312");
    expect(ratioOnPage(out["accent-text"])).toBeGreaterThanOrEqual(4.5);
    expect(out["text-muted"]).toBeUndefined();
  });

  it("raises secondary copy and boundaries under Increase Contrast", () => {
    const out = adjustedTokens(DAYLIGHT, { accent: null, increaseContrast: true });
    expect(ratioOnPage(out["text-muted"])).toBeGreaterThanOrEqual(7);
    expect(ratioOnPage(out["accent-text"])).toBeGreaterThanOrEqual(7);
    expect(ratioOnPage(out.border)).toBeGreaterThanOrEqual(3);
    expect(out.accent).toBeUndefined();
  });

  it("keeps brand-glyph-mark legible against Daylight's dark brand-field plate across dark, mid, and bright system accents", () => {
    const daylight = STOCK_FRAME.themes.find((t) => t.id === STOCK_LIGHT_THEME)!;
    const plate = parseHexColor(daylight.tokens["brand-field"]!)!;
    const page = parseHexColor(daylight.tokens["background"]!)!;

    for (const accent of ["#1e3a5f", "#4a4a4a", "#007aff", "#ffc600"]) {
      const out = adjustedTokens(daylight.tokens, { accent, increaseContrast: false });
      const glyphMark = parseHexColor(out["brand-glyph-mark"] ?? "")!;
      const signal = parseHexColor(out["accent-signal"] ?? "")!;
      expect(contrastRatio(glyphMark, plate, plate)).toBeGreaterThanOrEqual(3);
      expect(contrastRatio(signal, page, page)).toBeGreaterThanOrEqual(3);
    }
  });
});
