import { writeFileSync } from "node:fs";
import path from "node:path";
import { expect } from "@playwright/test";
import { modelIndependentWebE2e, openProjectFilesFixture } from "./helpers.ts";

modelIndependentWebE2e("open an editor, a new review and settings for the same project", async ({ page, request }) => {
  const { project } = await openProjectFilesFixture(page, request, {
    prefix: "project-surfaces", name: "Library",
    seed: (root) => writeFileSync(path.join(root, "library.ts"), "export const count = 1;\n"),
  });
  const capture = async (name: string) => {
    const dir = process.env.PW_DESKTOP_CAPTURE_DIR;
    if (dir) await page.screenshot({ animations: "disabled", path: path.join(dir, name + ".png") });
  };
  await page.getByTestId("files-tree-file").filter({ hasText: "library.ts" }).click();
  await expect(page.getByTestId("files-editor-host").filter({ visible: true })).toContainText("export const count = 1;");
  await capture("files");
  await page.evaluate((id) => {
    const h = (window as unknown as { __harness: { openReviewLens(id: string, scope: { kind: string }): unknown } }).__harness;
    h.openReviewLens(id, { kind: "new" });
  }, project.id);
  await expect(page.getByTestId("review-lens")).toBeVisible();
  await capture("review");
  await page.getByTestId("nav-settings").click();
  await expect(page.getByTestId("general-settings-panel")).toBeVisible();
  await capture("settings");
  await page.getByTestId("settings-nav-debug").click();
  await page.getByTestId("advanced-tab-cache").click();
  const scratch = page.getByTestId("cache-bucket-session_scratch");
  await expect(scratch).toBeVisible();
  await scratch.scrollIntoViewIfNeeded();
  await capture("storage");
});
