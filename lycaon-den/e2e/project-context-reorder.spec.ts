import { expect, type Locator } from "@playwright/test";
import {
  activateProject,
  apiCreateProjectWithRoot,
  e2eTempDir,
  e2eUniqueLabel,
  gotoShell,
  modelIndependentWebE2e,
  seedAppState,
} from "./helpers.ts";

async function center(locator: Locator) {
  const box = await locator.boundingBox();
  if (!box) throw new Error("Context reorder target is hidden");
  return { x: box.x + box.width / 2, y: box.y + box.height / 2 };
}

modelIndependentWebE2e("reorders Context only from its grip and persists on drop", async ({ page, request }) => {
  const project = await apiCreateProjectWithRoot(
    request, e2eTempDir(request, "context-reorder"), e2eUniqueLabel("ContextReorder"),
  );
  await seedAppState(page, { contextNav: { visible: ["search", "files", "security", "running"] } });
  await gotoShell(page);
  await activateProject(page, project.id);

  const customize = page.getByTestId("project-context-customize");
  const done = page.getByTestId("project-context-done");
  const list = page.getByTestId("project-context-visible");
  const rows = list.locator('[data-testid^="project-context-row-"]');
  const grip = page.getByTestId("project-context-grip-search");
  const dragging = list.locator(".project-context-zone__row--dragging");
  const order = () => rows.evaluateAll((entries) => entries.map(
    (entry) => entry.getAttribute("data-testid")?.replace("project-context-row-", ""),
  ));
  const original = ["search", "files", "security", "running"];
  const moved = ["files", "security", "search", "running"];
  const keyboardMoved = ["files", "search", "security", "running"];

  await customize.click();
  await expect.poll(order).toEqual(original);
  const from = await center(grip);
  const target = page.getByTestId("project-context-row-security");
  const to = await center(target);
  const body = await center(page.getByTestId("project-search-entry"));

  for (const [point, button] of [[body, "left"], [from, "right"]] as const) {
    await page.mouse.move(point.x, point.y);
    await page.mouse.down({ button });
    await page.mouse.move(point.x, to.y, { steps: 6 });
    await expect(dragging).toHaveCount(0);
    await page.mouse.up({ button });
    await expect.poll(order).toEqual(original);
  }

  async function startPointerDrag() {
    await page.mouse.move(from.x, from.y);
    await page.mouse.down();
    await page.mouse.move(from.x, to.y, { steps: 12 });
    await expect(dragging).toHaveCount(1);
    await expect(grip).toHaveCount(1);
    await expect.poll(async () => Math.abs((await center(target)).y - to.y)).toBeLessThan(1);
    await expect.poll(order).toEqual(original);
  }

  await startPointerDrag();
  await page.keyboard.press("Escape");
  await page.mouse.up();
  await expect(dragging).toHaveCount(0);
  await expect.poll(order).toEqual(original);

  await startPointerDrag();
  await page.mouse.up();
  await expect.poll(order).toEqual(moved);

  await grip.focus();
  await page.keyboard.press("Space");
  await expect(dragging).toHaveCount(1);
  await page.keyboard.press("Space");
  await expect(dragging).toHaveCount(0);
  await expect.poll(order).toEqual(moved);

  await page.keyboard.press("Space");
  await expect(dragging).toHaveCount(1);
  await page.keyboard.press("ArrowUp");
  await page.keyboard.press("Space");
  await expect.poll(order).toEqual(keyboardMoved);
  await expect(grip).toBeFocused();

  await page.keyboard.press("Space");
  await expect(dragging).toHaveCount(1);
  await done.click();
  await expect(grip).toHaveCount(0);
  await expect.poll(order).toEqual(keyboardMoved);
  await customize.click();
  await grip.focus();
  await page.keyboard.press("Space");
  await expect(dragging).toHaveCount(1);
  await page.keyboard.press("Escape");
  await expect(dragging).toHaveCount(0);
  await done.click();

  await page.reload();
  await activateProject(page, project.id);
  await expect(list).toBeVisible({ timeout: 60_000 });
  await expect.poll(order).toEqual(keyboardMoved);
});
