import { writeFileSync } from "node:fs";
import path from "node:path";
import { expect, type Locator } from "@playwright/test";
import { modelIndependentWebE2e, openProjectFilesFixture } from "./helpers.ts";

async function computedUserSelect(locator: Locator): Promise<string> {
  return locator.evaluate((el) => {
    const style = getComputedStyle(el);
    return style.userSelect || style.webkitUserSelect || "";
  });
}

modelIndependentWebE2e(
  "Files stage keeps content selectable and chrome unselectable in the built styles",
  async ({ page, request }) => {
    await openProjectFilesFixture(page, request, {
      prefix: "files-selection",
      name: "Files selection",
      seed: (root) =>
        writeFileSync(
          path.join(root, "notes.txt"),
          "selectable editor text\nsecond line of content\n",
        ),
    });

    const treeRow = page.locator(".den-files-tree__row").first();
    await expect(treeRow).toBeVisible();
    expect(await computedUserSelect(treeRow)).toBe("none");

    const emptyState = page.locator(".den-files-empty").first();
    if (await emptyState.isVisible()) {
      expect(await computedUserSelect(emptyState)).toBe("text");
    }

    await page.getByTestId("files-tree-file").filter({ hasText: "notes.txt" }).click();
    const host = page.getByTestId("files-editor-host").filter({ visible: true });
    const content = host.locator(".cm-content");
    await expect(content).toContainText("selectable editor text");

    // Computed selection on real visible chrome vs content nodes.
    expect(await computedUserSelect(content)).toBe("text");
    for (const selector of [
      ".den-files-tree__row",
      ".den-files-tabs",
      ".cm-gutters",
      ".den-files-editor__status",
    ]) {
      const node = page.locator(selector).filter({ visible: true }).first();
      await expect(node, `${selector} should be visible`).toBeVisible();
      expect(await computedUserSelect(node), `${selector} must be unselectable chrome`).toBe("none");
    }

    // Real pointer drag selects editor content.
    const firstLine = content.locator(".cm-line").first();
    const lineBox = await firstLine.boundingBox();
    expect(lineBox).toBeTruthy();
    await page.mouse.move(lineBox!.x + 4, lineBox!.y + lineBox!.height / 2);
    await page.mouse.down();
    await page.mouse.move(lineBox!.x + Math.min(lineBox!.width - 4, 140), lineBox!.y + lineBox!.height / 2, {
      steps: 6,
    });
    await page.mouse.up();
    const editorSelection = await page.evaluate(() => window.getSelection()?.toString() ?? "");
    expect(editorSelection.length).toBeGreaterThan(0);

    // Clearing selection and dragging across unselectable tree chrome selects nothing.
    await page.evaluate(() => window.getSelection()?.removeAllRanges());
    const rowBox = await treeRow.boundingBox();
    expect(rowBox).toBeTruthy();
    await page.mouse.move(rowBox!.x + 6, rowBox!.y + rowBox!.height / 2);
    await page.mouse.down();
    await page.mouse.move(rowBox!.x + Math.min(rowBox!.width - 6, 120), rowBox!.y + rowBox!.height / 2, {
      steps: 6,
    });
    await page.mouse.up();
    const chromeSelection = await page.evaluate(() => window.getSelection()?.toString() ?? "");
    expect(chromeSelection).toBe("");
  },
);
