import { expect } from "@playwright/test";
import { webE2e, expectShellReady } from "./helpers.ts";

type Rgb = { r: number; g: number; b: number };
type Rgba = Rgb & { a: number };

function parseRgba(value: string): Rgba {
  const match =
    /^rgba?\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)(?:\s*[,/]\s*([0-9.]+))?\s*\)$/.exec(
      value.trim(),
    );
  if (!match) throw new Error(`unexpected computed color: ${value}`);
  return {
    r: Number(match[1]),
    g: Number(match[2]),
    b: Number(match[3]),
    a: match[4] === undefined ? 1 : Number(match[4]),
  };
}

function compositeOver(fg: Rgba, alpha: number, bg: Rgb): Rgb {
  const a = Math.max(0, Math.min(1, fg.a * alpha));
  return {
    r: Math.round(fg.r * a + bg.r * (1 - a)),
    g: Math.round(fg.g * a + bg.g * (1 - a)),
    b: Math.round(fg.b * a + bg.b * (1 - a)),
  };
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

type RenderedBar = {
  fill: string;
  fillOpacity: number;
  opacity: number;
  width: number;
  height: number;
};

type RenderedMark = {
  visibility: string;
  display: string;
  glyphOpacity: number;
  svgOpacity: number;
  svgWidth: number;
  svgHeight: number;
  groupOpacity: number;
  plateFill: string;
  plateFillOpacity: number;
  plateOpacity: number;
  plateWidth: number;
  plateHeight: number;
  bars: RenderedBar[];
};

function assertPaintedMark(mark: RenderedMark, expectedBarFill?: string) {
  expect(mark.visibility).toBe("visible");
  expect(mark.display).not.toBe("none");
  expect(mark.glyphOpacity).toBe(1);
  expect(mark.svgOpacity).toBe(1);
  expect(mark.groupOpacity).toBe(1);
  expect(mark.svgWidth).toBeGreaterThan(0);
  expect(mark.svgHeight).toBeGreaterThan(0);
  expect(mark.plateWidth).toBeGreaterThan(0);
  expect(mark.plateHeight).toBeGreaterThan(0);

  const plate = parseRgba(mark.plateFill);
  expect(plate.a * mark.plateFillOpacity * mark.plateOpacity).toBe(1);

  const expectedAlphas = [0.25, 0.5, 0.75, 1];
  expect(mark.bars).toHaveLength(expectedAlphas.length);
  const paintedContrasts: number[] = [];
  for (const [index, bar] of mark.bars.entries()) {
    expect(bar.width).toBeGreaterThan(0);
    expect(bar.height).toBeGreaterThan(0);
    if (expectedBarFill) {
      expect(bar.fill).toBe(expectedBarFill);
    }
    const barColor = parseRgba(bar.fill);
    const barAlpha =
      bar.fillOpacity *
      bar.opacity *
      mark.groupOpacity *
      mark.svgOpacity *
      mark.glyphOpacity;
    expect(barColor.a * barAlpha).toBeCloseTo(expectedAlphas[index]!, 2);
    expect(contrast(barColor, plate)).toBeGreaterThanOrEqual(3);
    const painted = compositeOver(barColor, barAlpha, plate);
    const paintedContrast = contrast(painted, plate);
    expect(paintedContrast).toBeGreaterThan(1);
    paintedContrasts.push(paintedContrast);
  }
  for (let i = 1; i < paintedContrasts.length; i += 1) {
    expect(paintedContrasts[i]!).toBeGreaterThan(paintedContrasts[i - 1]!);
  }
  expect(paintedContrasts[paintedContrasts.length - 1]!).toBeGreaterThanOrEqual(3);
}

webE2e.describe("BrandLockup theme rendering", () => {
  webE2e("resolves legible plate and bar fills across stock and overridden themes and hides via visibility", async ({ page }) => {
    await page.goto("/");
    await expectShellReady(page);

    const glyph = page.locator(".den-brand-lockup__glyph").first();
    await expect(glyph).toBeVisible();

    const readRenderedMark = (): Promise<RenderedMark> =>
      glyph.evaluate((el) => {
        const glyphStyle = getComputedStyle(el);
        const svg = el.querySelector("svg");
        const svgStyle = svg ? getComputedStyle(svg) : null;
        const svgRect = svg?.getBoundingClientRect();
        const plate = svg?.querySelector(":scope > rect");
        const plateStyle = plate ? getComputedStyle(plate) : null;
        const plateRect = plate?.getBoundingClientRect();
        const group = svg?.querySelector(":scope > g");
        const groupStyle = group ? getComputedStyle(group) : null;
        const bars = Array.from(svg?.querySelectorAll("g > rect") ?? []).map((bar) => {
          const style = getComputedStyle(bar);
          const rect = bar.getBoundingClientRect();
          return {
            fill: style.fill,
            fillOpacity: Number(style.fillOpacity),
            opacity: Number(style.opacity),
            width: rect.width,
            height: rect.height,
          };
        });
        return {
          visibility: glyphStyle.visibility,
          display: glyphStyle.display,
          glyphOpacity: Number(glyphStyle.opacity),
          svgOpacity: svgStyle ? Number(svgStyle.opacity) : 0,
          svgWidth: svgRect?.width ?? 0,
          svgHeight: svgRect?.height ?? 0,
          groupOpacity: groupStyle ? Number(groupStyle.opacity) : 0,
          plateFill: plateStyle?.fill ?? "",
          plateFillOpacity: plateStyle ? Number(plateStyle.fillOpacity) : 0,
          plateOpacity: plateStyle ? Number(plateStyle.opacity) : 0,
          plateWidth: plateRect?.width ?? 0,
          plateHeight: plateRect?.height ?? 0,
          bars,
        };
      });

    // Configuration 1: live stock theme rendered in the styled browser.
    const stock = await readRenderedMark();
    assertPaintedMark(stock);

    // Configuration 2: Daylight plate with a system-accent-adjusted glyph mark on :root.
    await page.evaluate(() => {
      const root = document.documentElement;
      root.style.setProperty("--den-brand-field", "#1c1814");
      root.style.setProperty("--den-accent-signal", "#1e3a5f");
      root.style.setProperty("--den-brand-glyph-mark", "#7aa6e0");
    });
    const overridden = await readRenderedMark();
    expect(overridden.plateFill).toBe("rgb(28, 24, 20)");
    // Proves .den-brand-lockup inherits :root's --den-brand-glyph-mark instead of shadowing it with --den-accent-signal.
    assertPaintedMark(overridden, "rgb(122, 166, 224)");

    // Hiding the logomark toggles visibility without removing layout via display:none.
    await page.evaluate(() => {
      document.documentElement.setAttribute("data-den-logomark", "hidden");
    });
    const hidden = await readRenderedMark();
    expect(hidden.visibility).toBe("hidden");
    expect(hidden.display).not.toBe("none");
  });
});
