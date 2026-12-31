import { writeFileSync } from "node:fs";
import path from "node:path";
import { expect } from "@playwright/test";
import { modelIndependentWebE2e, openProjectFilesFixture } from "./helpers.ts";

modelIndependentWebE2e("watch-limit status note stays visible and ellipsized in narrow editor while secondary detail hides", async ({ page, request }) => {
  await page.setViewportSize({ width: 1440, height: 900 });

  await page.route("**/v1/projects/*/source/workspace*", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { roots?: Array<Record<string, unknown>> };
    const roots = Array.isArray(body.roots)
      ? body.roots.map((root) => ({
          ...root,
          watch: {
            state: "partial",
            watch_limit_reached: true,
            unwatched_directories: 1,
            recursive: false,
          },
        }))
      : body.roots;
    await route.fulfill({ response, json: { ...body, roots } });
  });

  await openProjectFilesFixture(page, request, {
    prefix: "editor-watch-limit-status",
    name: "Editor watch limit status",
    seed: (root) => {
      // UTF-8 BOM makes the real editor render files-editor-encoding-chip as a secondary status detail.
      writeFileSync(path.join(root, "sample.txt"), "\uFEFFhello from watched root\n");
    },
  });

  await page.getByTestId("files-tree-file").filter({ hasText: "sample.txt" }).click();
  const editor = page.getByTestId("files-editor").filter({ visible: true });
  const content = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  await expect(content).toContainText("hello from watched root");

  const statusBar = editor.locator(".den-files-editor__status");
  const statusNote = editor.getByTestId("files-editor-status-note");
  const secondaryDetail = editor.getByTestId("files-editor-encoding-chip");

  // Wide editor (> 620px): both the actionable watch-limit note and the real secondary detail are visible.
  await expect.poll(async () => (await editor.boundingBox())?.width ?? 0).toBeGreaterThan(620);
  await expect(statusNote).toBeVisible();
  await expect(statusNote).toContainText("fs.inotify.max_user_watches");
  await expect(secondaryDetail).toBeVisible();
  await expect(secondaryDetail).toHaveClass(/den-files-editor__status-detail/);
  await expect(secondaryDetail).not.toHaveClass(/den-files-editor__status-detail--actionable/);

  // Narrow editor (< 620px): actionable watch-limit note remains visible, stays inside the status bar,
  // and truncates with ellipsis while the secondary detail is hidden.
  for (const width of [1020, 920, 820, 720, 620]) {
    await page.setViewportSize({ width, height: 900 });
    const box = await editor.boundingBox();
    if (box && box.width > 0 && box.width < 620) break;
  }

  await expect.poll(async () => (await editor.boundingBox())?.width ?? 9999).toBeLessThan(620);
  await expect(editor).toHaveAttribute("data-editor-band", /\bmax-620\b/);
  await expect(statusNote).toBeVisible();
  await expect(secondaryDetail).toBeHidden();

  const noteBox = await statusNote.boundingBox();
  const barBox = await statusBar.boundingBox();
  expect(noteBox).not.toBeNull();
  expect(barBox).not.toBeNull();
  expect(noteBox!.width).toBeGreaterThan(0);
  expect(noteBox!.x).toBeGreaterThanOrEqual(barBox!.x - 1);
  expect(noteBox!.x + noteBox!.width).toBeLessThanOrEqual(barBox!.x + barBox!.width + 1);

  const metrics = await statusNote.evaluate((el) => {
    const style = getComputedStyle(el);
    return {
      textOverflow: style.textOverflow,
      overflowX: style.overflowX,
      scrollWidth: el.scrollWidth,
      clientWidth: el.clientWidth,
    };
  });
  expect(metrics.textOverflow).toBe("ellipsis");
  expect(metrics.overflowX).toBe("hidden");
  expect(metrics.scrollWidth).toBeGreaterThan(metrics.clientWidth);
});
