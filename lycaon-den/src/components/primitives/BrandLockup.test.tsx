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
  STOCK_LIGHT_THEME,
} from "../../contributions/theme-application.ts";

const BRANDING_CSS = readFileSync(
  join(dirname(fileURLToPath(import.meta.url)), "..", "..", "styling", "chrome", "branding.css"),
  "utf8",
);

describe("BrandLockup mounted surface and visibility", () => {
  let styleEl: HTMLStyleElement | undefined;

  afterEach(() => {
    clearTheme();
    styleEl?.remove();
    styleEl = undefined;
  });

  it("inherits root brand-glyph-mark override and hides via CSSOM visibility without display:none", () => {
    styleEl = document.createElement("style");
    styleEl.textContent = BRANDING_CSS;
    document.head.appendChild(styleEl);

    const daylight = STOCK_FRAME.themes.find((t) => t.id === STOCK_LIGHT_THEME)!;
    const { container } = render(() => <BrandLockup />);
    const lockup = container.querySelector(".den-brand-lockup")!;
    const glyph = container.querySelector(".den-brand-lockup__glyph")!;
    const svg = container.querySelector("svg")!;
    expect(lockup).toBeTruthy();
    expect(glyph).toBeTruthy();
    expect(svg).toBeTruthy();

    // System accent override on Daylight propagates --den-brand-glyph-mark through .den-brand-lockup.
    const darkAccent = { accent: "#1e3a5f", increaseContrast: false };
    const daylightAdjusted = adjustedTokens(daylight.tokens, darkAccent);
    applyTheme({ ...daylight, logomark: "shown" }, document.documentElement, darkAccent);
    expect(getComputedStyle(lockup).getPropertyValue("--den-brand-glyph-mark").trim()).toBe(
      daylightAdjusted["brand-glyph-mark"],
    );

    // Returning to stock Daylight clears the override.
    applyTheme({ ...daylight, logomark: "shown" }, document.documentElement);
    expect(getComputedStyle(lockup).getPropertyValue("--den-brand-glyph-mark").trim()).toBe("");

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
