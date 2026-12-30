import { expect, type Page } from "@playwright/test";
import { bootstrapChatSession, webE2e } from "./helpers.ts";

const ALL_THIRTEEN_BUCKETS = [
  { id: "web_index", present: true, rebuildable: true, bytes: 1024 },
  { id: "source_observations", present: true, rebuildable: true, bytes: 1024 },
  { id: "source_catalog", present: true, rebuildable: true, bytes: 1024 },
  { id: "fetch_cache", present: true, rebuildable: true, bytes: 1024 },
  { id: "osv_cache", present: true, rebuildable: true, bytes: 1024 },
  { id: "modelfeed", present: true, rebuildable: true, bytes: 1024 },
  { id: "pricing_cache", present: true, rebuildable: true, bytes: 1024 },
  { id: "browser_cache", present: true, rebuildable: true, bytes: 1024 },
  { id: "extension_cache", present: true, rebuildable: true, bytes: 1024 },
  { id: "scan_scratch", present: true, rebuildable: true, bytes: 1024 },
  { id: "worker_branches", present: true, rebuildable: true, bytes: 1024 },
  { id: "debug_logs", present: true, rebuildable: false, bytes: 1024 },
  { id: "session_scratch", present: true, rebuildable: false, bytes: 1024 },
] as const;

async function openCachePanel(page: Page) {
  await page
    .getByTestId("shell-nav-dock")
    .getByRole("button", { name: "Settings" })
    .click();
  await expect(page.getByTestId("settings-view")).toBeVisible();
  await page.getByTestId("settings-nav-debug").click();
  await page.getByTestId("advanced-tab-cache").click();
  await expect(page.getByTestId("advanced-panel-cache")).toBeVisible();
  await expect(page.getByTestId("cache-clear-all")).toBeEnabled();
}

webE2e.describe("clear all dialog layout", () => {
  for (const height of [480, 800]) {
    webE2e(
      `keeps both buttons inside the dialog and last line reachable at ${height}px height with all 13 kinds`,
      async ({ page, request }) => {
        await page.setViewportSize({ width: 1024, height });
        await bootstrapChatSession(page, request);

        await page.route("**/v1/local-data", async (route) => {
          if (route.request().method() === "GET") {
            await route.fulfill({
              status: 200,
              contentType: "application/json",
              body: JSON.stringify({ buckets: ALL_THIRTEEN_BUCKETS }),
            });
            return;
          }
          await route.continue();
        });
        const clearRequests: string[][] = [];
        await page.route("**/v1/local-data/clear", async (route) => {
          const body = route.request().postDataJSON() as { buckets?: string[] };
          clearRequests.push(body.buckets ?? []);
          await route.fulfill({
            status: 200,
            contentType: "application/json",
            body: JSON.stringify({
              results: ALL_THIRTEEN_BUCKETS.map((b) => ({ id: b.id, ok: true })),
            }),
          });
        });

        await openCachePanel(page);
        await page.getByTestId("cache-clear-all").click();

        const dialog = page.getByTestId("confirm-destructive-dialog");
        const cancelBtn = page.getByTestId("confirm-destructive-cancel");
        const okBtn = page.getByTestId("confirm-destructive-ok");
        await expect(dialog).toBeVisible();

        const dialogBox = await dialog.boundingBox();
        const cancelBox = await cancelBtn.boundingBox();
        const okBox = await okBtn.boundingBox();
        expect(dialogBox, "dialog boundingBox").not.toBeNull();
        expect(cancelBox, "cancel button boundingBox").not.toBeNull();
        expect(okBox, "ok button boundingBox").not.toBeNull();

        // Both buttons must lie strictly inside the dialog and the viewport.
        for (const [name, box] of [
          ["cancel", cancelBox!],
          ["ok", okBox!],
        ] as const) {
          expect(box.y, `${name} top >= dialog top`).toBeGreaterThanOrEqual(dialogBox!.y);
          expect(box.y + box.height, `${name} bottom <= dialog bottom`).toBeLessThanOrEqual(
            dialogBox!.y + dialogBox!.height + 1,
          );
          expect(box.y + box.height, `${name} bottom <= viewport height`).toBeLessThanOrEqual(height);
        }

        // The last line must be reachable by scrolling the dialog body.
        const lastLine = dialog.getByText("Chats, keys, and projects are kept.", { exact: true });
        await lastLine.scrollIntoViewIfNeeded();
        const lastLineBox = await lastLine.boundingBox();
        expect(lastLineBox, "last line boundingBox").not.toBeNull();
        expect(lastLineBox!.y, "last line top >= dialog top").toBeGreaterThanOrEqual(dialogBox!.y);
        expect(
          lastLineBox!.y + lastLineBox!.height,
          "last line bottom <= ok button top",
        ).toBeLessThanOrEqual(okBox!.y + 1);

        // Cancel button must be clickable and close the dialog.
        await cancelBtn.click();
        await expect(dialog).toBeHidden();

        // Reopen and confirm to verify the OK button is clickable too.
        await page.getByTestId("cache-clear-all").click();
        await expect(dialog).toBeVisible();
        await okBtn.click();
        await expect(dialog).toBeHidden();
        expect(clearRequests).toEqual([ALL_THIRTEEN_BUCKETS.map((b) => b.id)]);
      },
    );
  }
});
