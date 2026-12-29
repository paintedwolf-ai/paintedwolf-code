import { expect } from "@playwright/test";
import { webE2e, expectShellReady } from "./helpers.ts";

type Rgb = { r: number; g: number; b: number };

function parseRgb(value: string): Rgb {
  const match = /^rgba?\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)/.exec(value.trim());
  if (!match) throw new Error(`unexpected computed color: ${value}`);
  return { r: Number(match[1]), g: Number(match[2]), b: Number(match[3]) };
}

function relativeLuminance({ r, g, b }: Rgb): number {
  const linear = [r, g, b].map((channel) => {
    const s = channel / 255;
    return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
  });
  return 0.2126 * linear[0]! + 0.7152 * linear[1]! + 0.0722 * linear[2]!;
}

function contrast(a: Rgb, b: Rgb): number {
  const l1 = relativeLuminance(a);
  const l2 = relativeLuminance(b);
  const hi = Math.max(l1, l2);
  const lo = Math.min(l1, l2);
  return (hi + 0.05) / (lo + 0.05);
}

webE2e.describe("BrandLockup theme rendering", () => {
  webE2e("resolves legible plate and bar fills across stock and overridden themes and hides via visibility", async ({ page }) => {
    await page.goto("/");
    await expectShellReady(page);

    const glyph = page.locator(".den-brand-lockup__glyph").first();
    await expect(glyph).toBeVisible();

    const readRenderedFills = () =>
      glyph.evaluate((el) => {
        const svg = el.querySelector("svg");
        const plate = svg?.querySelector(":scope > rect");
        const bars = Array.from(svg?.querySelectorAll("g > rect") ?? []);
        return {
          plateFill: plate ? getComputedStyle(plate).fill : "",
          barFills: bars.map((bar) => getComputedStyle(bar).fill),
          visibility: getComputedStyle(el).visibility,
          display: getComputedStyle(el).display,
        };
      });

    // Configuration 1: live stock theme rendered in the styled browser.
    const stock = await readRenderedFills();
    expect(stock.barFills.length).toBeGreaterThanOrEqual(4);
    const stockPlate = parseRgb(stock.plateFill);
    for (const fill of stock.barFills) {
      expect(contrast(parseRgb(fill), stockPlate)).toBeGreaterThanOrEqual(3);
    }

    // Configuration 2: Daylight plate with a system-accent-adjusted glyph mark on :root.
    await page.evaluate(() => {
      const root = document.documentElement;
      root.style.setProperty("--den-brand-field", "#1c1814");
      root.style.setProperty("--den-accent-signal", "#1e3a5f");
      root.style.setProperty("--den-brand-glyph-mark", "#7aa6e0");
    });
    const overridden = await readRenderedFills();
    expect(overridden.plateFill).toBe("rgb(28, 24, 20)");
    for (const fill of overridden.barFills) {
      // Proves .den-brand-lockup inherits :root's --den-brand-glyph-mark instead of shadowing it with --den-accent-signal.
      expect(fill).toBe("rgb(122, 166, 224)");
      expect(contrast(parseRgb(fill), parseRgb(overridden.plateFill))).toBeGreaterThanOrEqual(3);
    }

    // Hiding the logomark toggles visibility without removing layout via display:none.
    await page.evaluate(() => {
      document.documentElement.setAttribute("data-den-logomark", "hidden");
    });
    const hidden = await readRenderedFills();
    expect(hidden.visibility).toBe("hidden");
    expect(hidden.display).not.toBe("none");
  });
});
