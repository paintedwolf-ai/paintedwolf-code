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

    const readBootState = () =>
      page.evaluate(() => {
        const fallback = document.getElementById("den-boot-fallback");
        const root = document.getElementById("root");
        return {
          appearance: document.documentElement.getAttribute("data-den-appearance"),
          appReady: document.body.classList.contains("den-app-ready"),
          rootChildCount: root ? root.childElementCount : -1,
          html: getComputedStyle(document.documentElement).backgroundColor,
          body: getComputedStyle(document.body).backgroundColor,
          fallback: fallback ? getComputedStyle(fallback).backgroundColor : null,
        };
      });

    const expectPreBundlePaint = async (
      colorScheme: "light" | "dark",
      bootTheme: string | null,
      expectedAppearance: "light" | "dark" | null,
      expectedRgb: string,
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
        appearance: expectedAppearance,
        appReady: false,
        rootChildCount: 0,
        html: expectedRgb,
        body: expectedRgb,
        fallback: expectedRgb,
      });
    };

    // 3. No remembered theme under system light (unstamped root).
    await expectPreBundlePaint("light", null, null, lightRgb);

    // 4. No remembered theme under system dark (unstamped root).
    await expectPreBundlePaint("dark", null, null, darkRgb);

    // 5. Explicit light boot-memo override while OS prefers dark.
    await expectPreBundlePaint("dark", JSON.stringify({ mode: "light" }), "light", lightRgb);

    // 6. Explicit dark boot-memo override while OS prefers light.
    await expectPreBundlePaint("light", JSON.stringify({ mode: "dark" }), "dark", darkRgb);
  });
});
