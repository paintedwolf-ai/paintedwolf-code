import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { expect } from "@playwright/test";
import { APP_STATE_STORAGE_SLICE_PREFIX } from "../shared/app-state-storage.ts";
import { webE2e, expectShellReady } from "./helpers.ts";

const here = dirname(fileURLToPath(import.meta.url));
const stockFixture = JSON.parse(
  readFileSync(join(here, "../src/platform/windows/stock-window-backdrop.fixture.json"), "utf8"),
) as { light: string; dark: string };

function hexToCssRgb(hex: string): string {
  const clean = hex.trim().replace(/^#/, "");
  const r = Number.parseInt(clean.slice(0, 2), 16);
  const g = Number.parseInt(clean.slice(2, 4), 16);
  const b = Number.parseInt(clean.slice(4, 6), 16);
  return `rgb(${r}, ${g}, ${b})`;
}

webE2e.describe("boot", () => {
  webE2e("sidecar connected with stable E2E state and no token field", async ({ page }) => {
    await page.goto("/");
    await expectShellReady(page);
    await expect(page.getByTestId("shell")).toHaveAttribute(
      "data-sidecar-status",
      "connected",
      { timeout: 60_000 },
    );
    await expect(page.getByTestId("critical-stop")).toHaveCount(0);
    const state = await page.evaluate((prefix) => {
      const slices: Record<string, unknown> = {};
      for (let index = 0; index < localStorage.length; index += 1) {
        const key = localStorage.key(index);
        if (!key?.startsWith(prefix)) continue;
        const slice = decodeURIComponent(key.slice(prefix.length));
        slices[slice] = JSON.parse(localStorage.getItem(key) ?? "null");
      }
      return slices;
    }, APP_STATE_STORAGE_SLICE_PREFIX);
    expect(JSON.stringify(state)).not.toMatch(/api_token|apiToken/i);
    expect(state).toMatchObject({
      onboarding: {completedSetupRevision: 2, completedLocalModelStepRevision: 2},
      firstTimeTips: { enabled: false },
    });
  });

  webE2e("computes stock light and dark window backdrop colors across system scheme and explicit overrides", async ({ page }) => {
    const lightRgb = hexToCssRgb(stockFixture.light);
    const darkRgb = hexToCssRgb(stockFixture.dark);

    // 1. Mounted shell under system light.
    await page.emulateMedia({ colorScheme: "light" });
    await page.goto("/");
    await expectShellReady(page);
    await expect.poll(() => page.evaluate(() => getComputedStyle(document.documentElement).backgroundColor)).toBe(lightRgb);

    // 2. Mounted shell under system dark.
    await page.emulateMedia({ colorScheme: "dark" });
    await page.goto("/");
    await expectShellReady(page);
    await expect.poll(() => page.evaluate(() => getComputedStyle(document.documentElement).backgroundColor)).toBe(darkRgb);

    // Hold the app entry bundle so we measure the real pre-bundle index.html bootstrap + inline boot script.
    let heldBundleRequests = 0;
    await page.route(/\/(?:src\/index\.tsx|assets\/index-[^/]+\.js)(?:\?|$)/, (route) => {
      heldBundleRequests += 1;
      return route.fulfill({ status: 200, contentType: "application/javascript", body: "" });
    });
    // Unmount the mounted shell from step 2 before mutating colorScheme/localStorage so its
    // matchMedia listener cannot rewrite paintedwolf.boot-theme after removeItem.
    await page.goto("/", { waitUntil: "domcontentloaded" });

    const readBootState = () =>
      page.evaluate(() => {
        const fallback = document.getElementById("den-boot-fallback");
        const root = document.getElementById("root");
        return {
          appearance: document.documentElement.getAttribute("data-den-appearance"),
          logomark: document.documentElement.getAttribute("data-den-logomark"),
          appReady: document.body.classList.contains("den-app-ready"),
          rootChildCount: root ? root.childElementCount : -1,
          html: getComputedStyle(document.documentElement).backgroundColor,
          body: getComputedStyle(document.body).backgroundColor,
          fallback: fallback ? getComputedStyle(fallback).backgroundColor : null,
          fallbackColor: fallback ? getComputedStyle(fallback).color : null,
        };
      });

    const lightTextRgb = hexToCssRgb("#1c1b1a");
    const darkTextRgb = hexToCssRgb("#e4e2df");

    const expectPreBundlePaint = async (
      colorScheme: "light" | "dark",
      bootTheme: string | null,
      expected: {
        appearance: "light" | "dark" | null;
        logomark?: "shown" | "hidden" | null;
        backgroundRgb: string;
        textRgb: string;
      },
    ) => {
      await page.emulateMedia({ colorScheme });
      await page.evaluate((value) => {
        if (value === null) {
          localStorage.removeItem("paintedwolf.boot-theme");
        } else {
          localStorage.setItem("paintedwolf.boot-theme", value);
        }
      }, bootTheme);
      heldBundleRequests = 0;
      await page.goto("/", { waitUntil: "domcontentloaded" });
      await expect.poll(() => heldBundleRequests).toBeGreaterThan(0);
      await expect.poll(readBootState).toEqual({
        appearance: expected.appearance,
        logomark: expected.logomark ?? null,
        appReady: false,
        rootChildCount: 0,
        html: expected.backgroundRgb,
        body: expected.backgroundRgb,
        fallback: expected.backgroundRgb,
        fallbackColor: expected.textRgb,
      });
    };

    // 3. No remembered theme under system light (unstamped root).
    await expectPreBundlePaint("light", null, {
      appearance: null,
      backgroundRgb: lightRgb,
      textRgb: lightTextRgb,
    });

    // 4. No remembered theme under system dark (unstamped root).
    await expectPreBundlePaint("dark", null, {
      appearance: null,
      backgroundRgb: darkRgb,
      textRgb: darkTextRgb,
    });

    // 5. Explicit light boot-memo override while OS prefers dark.
    await expectPreBundlePaint("dark", JSON.stringify({ mode: "light" }), {
      appearance: "light",
      backgroundRgb: lightRgb,
      textRgb: lightTextRgb,
    });

    // 6. Explicit dark boot-memo override while OS prefers light.
    await expectPreBundlePaint("light", JSON.stringify({ mode: "dark" }), {
      appearance: "dark",
      backgroundRgb: darkRgb,
      textRgb: darkTextRgb,
    });

    // 7. Custom theme memo replays custom first-paint colors and logomark before the bundle loads.
    const customDarkBg = "#122334";
    const customDarkText = "#dce8f5";
    await expectPreBundlePaint(
      "light",
      JSON.stringify({
        mode: "dark",
        dark: {
          style: `--den-background:${customDarkBg};--den-text:${customDarkText};`,
          logomark: "hidden",
        },
      }),
      {
        appearance: "dark",
        logomark: "hidden",
        backgroundRgb: hexToCssRgb(customDarkBg),
        textRgb: hexToCssRgb(customDarkText),
      },
    );

    // 8. System mode with a custom light/dark theme pair selects the matching scheme paint.
    const customLightBg = "#f4efe6";
    const customLightText = "#231f1a";
    const customPairMemo = JSON.stringify({
      mode: "system",
      light: {
        style: `--den-background:${customLightBg};--den-text:${customLightText};`,
        logomark: "shown",
      },
      dark: {
        style: `--den-background:${customDarkBg};--den-text:${customDarkText};`,
        logomark: "hidden",
      },
    });
    await expectPreBundlePaint("light", customPairMemo, {
      appearance: "light",
      logomark: "shown",
      backgroundRgb: hexToCssRgb(customLightBg),
      textRgb: hexToCssRgb(customLightText),
    });
    await expectPreBundlePaint("dark", customPairMemo, {
      appearance: "dark",
      logomark: "hidden",
      backgroundRgb: hexToCssRgb(customDarkBg),
      textRgb: hexToCssRgb(customDarkText),
    });

    // 9. Mixed theme pairs (custom light + stock dark, and stock light + custom dark).
    const customLightStockDarkMemo = JSON.stringify({
      mode: "system",
      light: {
        style: `--den-background:${customLightBg};--den-text:${customLightText};`,
        logomark: "shown",
      },
    });
    await expectPreBundlePaint("light", customLightStockDarkMemo, {
      appearance: "light",
      logomark: "shown",
      backgroundRgb: hexToCssRgb(customLightBg),
      textRgb: hexToCssRgb(customLightText),
    });
    await expectPreBundlePaint("dark", customLightStockDarkMemo, {
      appearance: "dark",
      logomark: null,
      backgroundRgb: darkRgb,
      textRgb: darkTextRgb,
    });

    const stockLightCustomDarkMemo = JSON.stringify({
      mode: "system",
      dark: {
        style: `--den-background:${customDarkBg};--den-text:${customDarkText};`,
        logomark: "hidden",
      },
    });
    await expectPreBundlePaint("light", stockLightCustomDarkMemo, {
      appearance: "light",
      logomark: null,
      backgroundRgb: lightRgb,
      textRgb: lightTextRgb,
    });
    await expectPreBundlePaint("dark", stockLightCustomDarkMemo, {
      appearance: "dark",
      logomark: "hidden",
      backgroundRgb: hexToCssRgb(customDarkBg),
      textRgb: hexToCssRgb(customDarkText),
    });
  });
});
