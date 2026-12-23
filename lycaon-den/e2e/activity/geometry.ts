import { writeFileSync } from "node:fs";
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

export async function activityGeometry(stage: Locator) {
  return stage.evaluate(pane => {
    const bounds = pane.getBoundingClientRect();
    const box = (element?: Element | null) => {
      if (!element?.getClientRects().length) return null;
      const { left, top, width, height } = element.getBoundingClientRect();
      return { x: left - bounds.left, y: top - bounds.top, width, height };
    };
    const control = (selector: string) => box(pane.querySelector(selector));
    const viewport = pane.querySelector('[data-testid="activity-editor-viewport"], [data-testid="activity-list-viewport"]');
    const headings = pane.querySelectorAll(".den-stage-activity-empty, .den-stage-activity-group legend, [data-testid=standing-watch-name-input], [data-testid=activity-standing-watches-section] > h2");
    return {
      pane: box(pane), chrome: control(".den-browse-chrome"),
      leading: control(".den-stage-back, .den-stage-activity-title") ?? control(".den-browse-chrome__title"),
      content: Array.from(headings, box),
      viewport: viewport && {
        frame: box(viewport), clientWidth: viewport.clientWidth, clientHeight: viewport.clientHeight,
        scrollWidth: viewport.scrollWidth, scrollHeight: viewport.scrollHeight, scrollTop: viewport.scrollTop,
      },
      footer: control(".den-stage-activity-footer"), save: control('[data-testid="standing-watch-editor-save"]'),
      lastField: box(pane.querySelector('input[type="checkbox"]')?.closest("label")), focus: box(pane.querySelector(":focus")),
    };
  });
}

export async function capturePane(stage: Locator, info: TestInfo, view: string, beforeScroll?: Awaited<ReturnType<typeof activityGeometry>>) {
  const geometry = await activityGeometry(stage);
  writeFileSync(info.outputPath("activity-" + view + ".json"), JSON.stringify({ ...geometry, beforeScroll }, null, 2));
  await stage.screenshot({ path: info.outputPath("activity-" + view + ".png"), animations: "disabled" });
  return geometry;
}

export async function captureActivity(stage: Locator, info: TestInfo, view: string, beforeScroll?: Awaited<ReturnType<typeof activityGeometry>>) {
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
  const { content, leading } = await capturePane(stage, info, view, beforeScroll);
  expect(content.length).toBeGreaterThan(0);
  for (const item of content) expect(Math.abs(item!.x - leading!.x)).toBeLessThanOrEqual(1);
}
