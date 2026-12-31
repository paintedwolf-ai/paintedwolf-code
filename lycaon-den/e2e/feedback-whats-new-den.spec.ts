import { readFileSync } from "node:fs";
import { expect, type Download, type Page } from "@playwright/test";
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

function listZipEntries(bytes: Buffer): string[] {
  // Locate the End of Central Directory record (signature 0x06054b50).
  let eocdOffset = -1;
  const minOffset = Math.max(0, bytes.length - 65_557);
  for (let offset = bytes.length - 22; offset >= minOffset; offset--) {
    if (bytes.readUInt32LE(offset) === 0x06054b50) {
      eocdOffset = offset;
      break;
    }
  }
  expect(eocdOffset, "diagnostics archive missing ZIP EOCD record").toBeGreaterThanOrEqual(0);
  const entryCount = bytes.readUInt16LE(eocdOffset + 10);
  let cursor = bytes.readUInt32LE(eocdOffset + 16);
  const entries: string[] = [];
  for (let i = 0; i < entryCount; i++) {
    expect(bytes.readUInt32LE(cursor), `invalid ZIP central directory header at index ${i}`).toBe(0x02014b50);
    const nameLen = bytes.readUInt16LE(cursor + 28);
    const extraLen = bytes.readUInt16LE(cursor + 30);
    const commentLen = bytes.readUInt16LE(cursor + 32);
    entries.push(bytes.subarray(cursor + 46, cursor + 46 + nameLen).toString("utf8"));
    cursor += 46 + nameLen + extraLen + commentLen;
  }
  return entries;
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
      const downloads: Download[] = [];
      page.on("download", (download) => {
        downloads.push(download);
      });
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
      expect(downloads).toEqual([]);
      expect(opened).toEqual([]);
      expect(externalRequests).toEqual([]);

      // Successful local export downloads the exact bundle bytes and reveals Issues without opening it.
      const [download, exportResponse] = await Promise.all([
        page.waitForEvent("download", { timeout: 30_000 }),
        page.waitForResponse(
          (res) =>
            res.request().method() === "GET" &&
            new URL(res.url()).pathname === diagnosticsExportPath &&
            res.ok(),
          { timeout: 30_000 },
        ),
        saveButton.click(),
      ]);
      await expect(page.getByTestId("report-bug-path")).toBeVisible({
        timeout: 30_000,
      });
      expect(download.suggestedFilename()).toMatch(
        /^painted-wolf-code-diagnostics-.*\.zip$/,
      );
      const downloadPath = await download.path();
      expect(downloadPath).toBeTruthy();
      const downloadedBytes = readFileSync(downloadPath!);
      const responseBytes = await exportResponse.body();
      expect(downloadedBytes.length).toBeGreaterThan(0);
      expect(downloadedBytes.equals(responseBytes)).toBe(true);
      expect(downloadedBytes.subarray(0, 2).toString("utf8")).toBe("PK");
      expect(listZipEntries(downloadedBytes)).toEqual(
        expect.arrayContaining(["manifest.json", "health.json", "preflight.json"]),
      );
      expect(downloads).toHaveLength(1);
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
      expect(opened).toEqual([ISSUES_URL]);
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
      expect(RELEASED_VERSION).toBeTruthy();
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
        // An absent acknowledgement seeds the running version.
      });
      await page.goto("/");
      await expect(page.getByTestId("home-view")).toBeVisible({
        timeout: 30_000,
      });
      // First use persists the running version without an announcement.
      await expect.poll(() => whatsNewLatch(page), { timeout: 15_000 }).toBe(RELEASED_VERSION);
      await expect(page.locator('[data-notice-code="whats_new"]')).toHaveCount(0);

      await page.reload();
      await expect(page.getByTestId("home-view")).toBeVisible({
        timeout: 30_000,
      });
      expect(await whatsNewLatch(page)).toBe(RELEASED_VERSION);
      await expect(page.locator('[data-notice-code="whats_new"]')).toHaveCount(0);
    },
  );
});
