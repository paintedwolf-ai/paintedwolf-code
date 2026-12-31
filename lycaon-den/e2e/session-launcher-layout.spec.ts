import { expect, type Locator } from "@playwright/test";
import { bootstrapChatSession, liveChatStage, webE2e } from "./helpers.ts";

type TileMeasurement = {
  testId: string;
  top: number;
  left: number;
  right: number;
  width: number;
  iconVisible: boolean;
  labelVisible: boolean;
  labelDisplay: string;
};

type LauncherMeasurement = {
  launcherLeft: number;
  launcherRight: number;
  launcherWidth: number;
  launcherOverflow: boolean;
  gridOverflow: boolean;
  tiles: TileMeasurement[];
};

async function measureLauncher(launcher: Locator): Promise<LauncherMeasurement> {
  return launcher.evaluate((root) => {
    const launcherRect = root.getBoundingClientRect();
    const grid = root.querySelector<HTMLElement>(".den-session-launcher__grid");
    const gridOverflow = grid ? grid.scrollWidth > grid.clientWidth + 1 : true;
    const tileEls = Array.from(root.querySelectorAll<HTMLElement>(".den-session-launcher__tile"));
    const tiles = tileEls.map((tile) => {
      const rect = tile.getBoundingClientRect();
      const icon = tile.querySelector<HTMLElement>(".den-session-launcher__tile-icon");
      const label = tile.querySelector<HTMLElement>(".den-session-launcher__tile-title");
      const iconRect = icon?.getBoundingClientRect();
      const labelRect = label?.getBoundingClientRect();
      const iconStyle = icon ? getComputedStyle(icon) : null;
      const labelStyle = label ? getComputedStyle(label) : null;
      return {
        testId: tile.getAttribute("data-testid") ?? "",
        top: rect.top,
        left: rect.left,
        right: rect.right,
        width: rect.width,
        iconVisible: Boolean(
          iconStyle &&
            iconStyle.display !== "none" &&
            iconStyle.visibility !== "hidden" &&
            iconRect &&
            iconRect.width > 0 &&
            iconRect.height > 0,
        ),
        labelVisible: Boolean(
          labelStyle &&
            labelStyle.display !== "none" &&
            labelStyle.visibility !== "hidden" &&
            labelRect &&
            labelRect.width > 0 &&
            labelRect.height > 0,
        ),
        labelDisplay: labelStyle?.display ?? "",
      };
    });
    return {
      launcherLeft: launcherRect.left,
      launcherRight: launcherRect.right,
      launcherWidth: launcherRect.width,
      launcherOverflow: root.scrollWidth > root.clientWidth + 1,
      gridOverflow,
      tiles,
    };
  });
}

function expectSingleRowWithoutOverflow(m: LauncherMeasurement): void {
  expect(m.tiles.length).toBeGreaterThanOrEqual(2);
  expect(m.launcherOverflow).toBe(false);
  expect(m.gridOverflow).toBe(false);
  const firstTop = m.tiles[0]!.top;
  let prevRight = m.launcherLeft - 1;
  for (const tile of m.tiles) {
    expect(Math.abs(tile.top - firstTop)).toBeLessThanOrEqual(1);
    expect(tile.left).toBeGreaterThanOrEqual(prevRight - 1);
    expect(tile.right).toBeLessThanOrEqual(m.launcherRight + 1);
    expect(tile.iconVisible).toBe(true);
    prevRight = tile.right;
  }
}

webE2e("new chat workflow launcher tiles adapt across wide, narrow, and very narrow widths", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 960 });
  const workflowsReady = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      response.url().includes("/v1/workflows") &&
      response.status() === 200,
  );
  await bootstrapChatSession(page);
  await workflowsReady;

  const stage = liveChatStage(page);
  const launcher = stage.getByTestId("session-workflow-launcher");
  await expect(launcher).toBeVisible();

  const tileLocators = launcher.locator(".den-session-launcher__tile");
  await expect.poll(() => tileLocators.count()).toBeGreaterThanOrEqual(2);

  // Capture each tile's accessible name at wide width and require it at every width.
  const count = await tileLocators.count();
  const accessibleNames: string[] = [];
  for (let i = 0; i < count; i++) {
    const label = await tileLocators.nth(i).getAttribute("aria-label");
    expect(label, `tile ${i} missing aria-label`).toBeTruthy();
    accessibleNames.push(label!);
    await expect(tileLocators.nth(i)).toHaveAccessibleName(label!);
  }

  // Wide container: one row, no overflow, icons and labels visible.
  const wide = await measureLauncher(launcher);
  expectSingleRowWithoutOverflow(wide);
  for (const tile of wide.tiles) {
    expect(tile.labelVisible).toBe(true);
  }

  // Narrow container: still one row, no overflow, icons visible, accessible names preserved.
  await page.setViewportSize({ width: 660, height: 900 });
  await expect
    .poll(async () => (await measureLauncher(launcher)).launcherWidth)
    .toBeLessThan(wide.launcherWidth);
  const narrow = await measureLauncher(launcher);
  expectSingleRowWithoutOverflow(narrow);
  for (let i = 0; i < count; i++) {
    await expect(tileLocators.nth(i)).toHaveAccessibleName(accessibleNames[i]!);
  }

  // Very narrow container: each tile drops below 6.5rem so its own container query
  // hides the label while keeping the icon, single row, no overflow, and accessible name.
  await page.setViewportSize({ width: 360, height: 900 });
  await expect
    .poll(async () => (await measureLauncher(launcher)).tiles.every((tile) => !tile.labelVisible))
    .toBe(true);
  const veryNarrow = await measureLauncher(launcher);
  expect(veryNarrow.launcherWidth).toBeLessThan(narrow.launcherWidth);
  expectSingleRowWithoutOverflow(veryNarrow);
  for (const tile of veryNarrow.tiles) {
    expect(tile.labelVisible).toBe(false);
    expect(tile.labelDisplay).toBe("none");
  }
  for (let i = 0; i < count; i++) {
    await expect(tileLocators.nth(i)).toHaveAccessibleName(accessibleNames[i]!);
  }

  // Widening again restores labels.
  await page.setViewportSize({ width: 1440, height: 960 });
  await expect
    .poll(async () => (await measureLauncher(launcher)).tiles.every((tile) => tile.labelVisible))
    .toBe(true);
});
