import { expect } from "@playwright/test";
import { webE2e } from "./helpers.ts";

webE2e.describe("boot theme fallback under dark OS media", () => {
  webE2e("paints dark fallback when unstamped and opts out when stamped light", async ({ page }) => {
    await page.emulateMedia({ colorScheme: "dark" });

    // Hold the app bundle so we observe the inline index.html boot fallback before JS hydrates.
    await page.route("**/src/index.tsx*", async (route) => {
      await route.fulfill({ status: 200, contentType: "application/javascript", body: "" });
    });

    // 1. Unstamped root under prefers-color-scheme: dark uses dark boot fallback (#191817).
    await page.addInitScript(() => {
      localStorage.removeItem("paintedwolf.boot-theme");
    });
    await page.goto("/");
    const unstampedBg = await page.evaluate(() => ({
      attr: document.documentElement.getAttribute("data-den-appearance"),
      bg: getComputedStyle(document.documentElement).backgroundColor,
    }));
    expect(unstampedBg.attr).toBeNull();
    expect(unstampedBg.bg).toBe("rgb(25, 24, 23)");

    // 2. Stamped light memo opts out of the dark OS media query and paints light (#ffffff).
    await page.addInitScript(() => {
      localStorage.setItem(
        "paintedwolf.boot-theme",
        JSON.stringify({ mode: "light", light: null, dark: null }),
      );
    });
    await page.goto("/");
    const stampedLight = await page.evaluate(() => ({
      attr: document.documentElement.getAttribute("data-den-appearance"),
      bg: getComputedStyle(document.documentElement).backgroundColor,
    }));
    expect(stampedLight.attr).toBe("light");
    expect(stampedLight.bg).toBe("rgb(255, 255, 255)");
  });
});
