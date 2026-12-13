import { expect, type Locator, type TestInfo } from "@playwright/test";

export async function sizeActivity(stage: Locator, width: number, height: number) {
  await stage.evaluate(async (pane, bounds) => {
    await document.fonts.ready;
    Object.assign(pane.style, { width: bounds.width + "px", height: bounds.height + "px", flex: "none" });
  }, { width, height });
  await expect.poll(() => stage.evaluate(pane => ({
    width: pane.clientWidth, height: pane.clientHeight,
    narrow: pane.getAttribute("data-browse-band")?.split(" ").includes("max-560") ?? false,
  }))).toEqual({ width, height, narrow: width <= 560 });
}

export async function captureActivity(stage: Locator, info: TestInfo, view: string) {
  const viewport = stage.getByTestId(/^activity-(editor|list)-viewport$/);
  await expect(viewport).toHaveCount(1);
  await expect(viewport.locator(".os-scrollbar")).toHaveCount(0);
  await expect.poll(() => stage.evaluate(pane => {
    const bounds = pane.getBoundingClientRect();
    const visible = (node: Element) => node.getClientRects().length > 0;
    const limit = (node: Element) => {
      const box = node.getBoundingClientRect();
      return box.left >= bounds.left - 1 && box.right <= bounds.right + 1;
    };
    const controls = pane.querySelectorAll("button, input:not([type=hidden]), textarea, select");
    return Array.from(controls).filter(node => visible(node) && !limit(node))
      .map(node => node.getAttribute("data-testid") ?? node.tagName);
  })).toEqual([]);
  await expect.poll(() => viewport.evaluate(box => box.scrollWidth - box.clientWidth)).toBe(0);
  const offsets = await stage.evaluate(pane => {
    const leading = pane.querySelector(".den-stage-back, .den-stage-activity-title")!.getBoundingClientRect().left;
    const elements = pane.querySelectorAll(".den-stage-activity-empty, .den-stage-activity-group legend, [data-testid=standing-watch-name-input], [data-testid=activity-standing-watches-section] > h2");
    return Array.from(elements, el => el.getBoundingClientRect().left - leading);
  });
  expect(offsets.length).toBeGreaterThan(0);
  for (const offset of offsets) expect(Math.abs(offset)).toBeLessThanOrEqual(1);
  await stage.screenshot({ path: info.outputPath("activity-" + view + ".png"), animations: "disabled" });
}
