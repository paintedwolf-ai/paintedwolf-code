import { readFileSync } from "node:fs";
import { expect, type Page } from "@playwright/test";
import { appStateStorageSliceKey } from "../shared/app-state-storage.ts";
import {
  apiConfig,
  bootstrapChatSession,
  seedAppState,
  webE2e,
} from "./helpers.ts";

const WHATS_NEW_STATE_KEY = appStateStorageSliceKey("whatsNew");

const ISSUES_URL = "https://github.com/paintedwolf-ai/paintedwolf-code/issues";

// What's New shows only a version whose notes the changelog carries.
const RELEASED_VERSION = /^## \[([^\]]+)\]/m.exec(
  readFileSync(new URL("../../CHANGELOG.md", import.meta.url), "utf8"),
)?.[1] ?? "";

async function openAboutPanel(page: Page) {
  await page
    .getByTestId("shell-nav-dock")
    .getByRole("button", { name: "Settings" })
    .click();
  await expect(page.getByTestId("settings-view")).toBeVisible({
    timeout: 15_000,
  });
  await page.getByTestId("settings-nav-general").click();
  await page.getByTestId("general-tab-about").click();
  await expect(page.getByTestId("general-panel-about")).toBeVisible();
  await expect(page.getByTestId("about-settings-panel")).toBeVisible();
}

async function whatsNewLatch(page: Page): Promise<string | null> {
  return page.evaluate((key) => {
    const raw = localStorage.getItem(key);
    if (!raw) return null;
    const whatsNew = JSON.parse(raw) as { lastSeenVersion?: string };
    return whatsNew.lastSeenVersion ?? null;
  }, WHATS_NEW_STATE_KEY);
}

webE2e.describe("feedback + what's new den", () => {
  webE2e(
    "Report a bug saves the bundle and opens GitHub Issues only after explicit action",
    async ({ page }) => {
      const externalRequests: string[] = [];
      const diagnosticsExportPath = new URL("/v1/diagnostics/export", apiConfig().apiUrl).pathname;
      let failNextBundleOnce = true;
      await page.route("**/*", async (route) => {
        const req = route.request();
        const url = req.url();
        let parsed: URL | null = null;
        try {
          parsed = new URL(url);
        } catch {
          parsed = null;
        }
        const pageOrigin = page.url().startsWith("http") ? new URL(page.url()).origin : "";
        const isLocal =
          parsed != null &&
          (parsed.hostname === "127.0.0.1" ||
            parsed.hostname === "localhost" ||
            parsed.hostname === "::1" ||
            (pageOrigin !== "" && parsed.origin === pageOrigin));
        if (!isLocal && parsed != null && (parsed.protocol === "http:" || parsed.protocol === "https:")) {
          externalRequests.push(`${req.method()} ${url}`);
          await route.abort();
          return;
        }
        if (
          failNextBundleOnce &&
          req.method() === "GET" &&
          isLocal &&
          parsed != null &&
          parsed.pathname === diagnosticsExportPath
        ) {
          failNextBundleOnce = false;
          await route.fulfill({
            status: 500,
            contentType: "application/json",
            body: JSON.stringify({ error: { code: "internal_error", message: "simulated export failure" } }),
          });
          return;
        }
        await route.continue();
      });

      const opened: string[] = [];
      await page.exposeFunction("__e2eNoteOpen", (url: string) => {
        opened.push(url);
      });
      await page.addInitScript(() => {
        const w = window as unknown as {
          open: typeof window.open;
          __e2eNoteOpen?: (url: string) => void;
        };
        // Non-forwarding sink prevents real external windows while recording exact open intent.
        w.open = ((url?: string | URL) => {
          if (url != null) {
            w.__e2eNoteOpen?.(String(url));
          }
          return null;
        }) as typeof window.open;
      });

      await bootstrapChatSession(page);

      await openAboutPanel(page);
      await expect(page.getByTestId("about-report-bug")).toBeVisible();
      await page.getByTestId("about-report-bug").click();
      await expect(page.getByTestId("report-bug-dialog")).toBeVisible();
      await expect(page.getByTestId("report-bug-explain")).toContainText(
        /nothing is sent automatically/i,
      );

      await expect(page.getByTestId("report-bug-open-issues")).toHaveCount(0);
      expect(opened).toEqual([]);
      expect(externalRequests).toEqual([]);

      // Failed local export surfaces error, re-enables save after settlement, and opens nothing.
      const saveButton = page.getByTestId("report-bug-save");
      await saveButton.click();
      await expect(page.getByTestId("report-bug-error")).toBeVisible({
        timeout: 15_000,
      });
      await expect(saveButton).toBeEnabled({ timeout: 15_000 });
      await expect(page.getByTestId("report-bug-open-issues")).toHaveCount(0);
      expect(opened).toEqual([]);
      expect(externalRequests).toEqual([]);

      // Successful local export reveals the Issues button without opening it prematurely.
      await saveButton.click();
      await expect(page.getByTestId("report-bug-path")).toBeVisible({
        timeout: 30_000,
      });
      await expect(page.getByTestId("report-bug-filename")).toContainText(
        /Do not attach/i,
      );
      await expect(page.getByTestId("report-bug-open-issues")).toContainText(
        /GitHub Issues/i,
      );
      expect(opened).toEqual([]);
      expect(externalRequests).toEqual([]);

      // Only the explicit Issues click records the exact destination URL.
      await page.getByTestId("report-bug-open-issues").click();
      await expect.poll(() => opened.length).toBe(1);
      expect(opened[0]).toMatch(new RegExp(`^${ISSUES_URL.replaceAll("/", "\\/")}`));
      expect(externalRequests).toEqual([]);
    },
  );

  webE2e(
    "What's New shows for an older latch and Got it latches",
    async ({ page }) => {
      // A released version supplies visible release notes.
      await page.route("**/health", async (route) => {
        const res = await route.fetch();
        const json = (await res.json()) as Record<string, unknown>;
        await route.fulfill({
          status: res.status(),
          contentType: "application/json",
          body: JSON.stringify({ ...json, version: RELEASED_VERSION }),
        });
      });

      await seedAppState(page, {
        whatsNew: { lastSeenVersion: "0.9.0" },
      });
      await page.goto("/");
      await expect(page.getByTestId("home-view")).toBeVisible({
        timeout: 30_000,
      });
      expect(await whatsNewLatch(page)).toBe("0.9.0");

      await expect(page.locator('[data-notice-code="whats_new"]')).toBeVisible({
        timeout: 30_000,
      });
      await expect(page.locator('[data-notice-code="whats_new"]')).toContainText(
        `What’s new in ${RELEASED_VERSION}`,
      );
      // One announcement, from the shared notice store.
      await expect(page.getByText(`What’s new in ${RELEASED_VERSION}`)).toHaveCount(1);
      const announcement = page.locator('[data-notice-code="whats_new"]');
      await announcement.getByRole("button", { name: "Read more" }).click();
      await expect(page.getByTestId("whats-new-dialog")).toBeVisible();
      await page.getByTestId("whats-new-dialog-close").click();
      await expect(announcement).toBeVisible();
      expect(await whatsNewLatch(page)).toBe("0.9.0");
      await expect(page.getByRole("button", { name: "Got it", exact: true })).toBeVisible();
      await page.getByRole("button", { name: "Got it", exact: true }).click();
      await expect(page.locator('[data-notice-code="whats_new"]')).toHaveCount(0);

      await expect.poll(() => whatsNewLatch(page)).toBe(RELEASED_VERSION);
      await page.reload();
      await expect(page.getByTestId("home-view")).toBeVisible({ timeout: 30_000 });
      await expect(announcement).toHaveCount(0);
      expect(await whatsNewLatch(page)).toBe(RELEASED_VERSION);
    },
  );

  webE2e(
    "unset What's New latch initializes durable seed and stays quiet across reload",
    async ({ page }) => {
      await seedAppState(page, {
        // An absent acknowledgement seeds the running version.
      });
      await page.goto("/");
      await expect(page.getByTestId("home-view")).toBeVisible({
        timeout: 30_000,
      });
      // First use persists the running version without an announcement.
      await expect.poll(() => whatsNewLatch(page), { timeout: 15_000 }).toBeTruthy();
      const seededVersion = await whatsNewLatch(page);
      expect(seededVersion).toBeTruthy();
      await expect(page.locator('[data-notice-code="whats_new"]')).toHaveCount(0);

      await page.reload();
      await expect(page.getByTestId("home-view")).toBeVisible({
        timeout: 30_000,
      });
      expect(await whatsNewLatch(page)).toBe(seededVersion);
      await expect(page.locator('[data-notice-code="whats_new"]')).toHaveCount(0);
    },
  );
});
