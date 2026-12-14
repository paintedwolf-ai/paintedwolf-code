import { activityGeometry, captureActivity, sizeActivity } from "./geometry.ts";
import { expect } from "@playwright/test";
import { activateProject, apiCreateProjectWithRoot, e2eTempDir, e2eUniqueLabel, gotoShell, webE2e } from "../helpers.ts";

webE2e("Activity restores the viewport and keyboard origin after rows arrive", async ({ page, request }, info) => {
  await page.setViewportSize({ width: 1800, height: 1000 });
  const project = await apiCreateProjectWithRoot(request, e2eTempDir(request, "activity"), e2eUniqueLabel("Activity"));
  await page.route(`**/v1/projects/${project.id}/watches/*/runs**`, route => route.fulfill({ json: { runs: [] } }));
  await gotoShell(page);
  await activateProject(page, project.id);
  await page.getByTestId("project-running-entry").click();
  await expect(page.getByTestId("project-running-empty")).toBeVisible();
  await page.evaluate(async project_id => {
    await document.fonts.ready;
    const store = await import(/* @vite-ignore */ String("/src/watches/watches-store.ts")) as typeof import("../../src/watches/watches-store.ts");
    for (let i = 1; i <= 45; i++) {
      const created_at = new Date(i * 60_000).toISOString();
      store.upsertStandingWatchInStore({
        watch_id: String(i), project_id, owner_person_id: "owner", name: "Watch " + i, prompt: "Check branch",
        conditions: [{ kind: "timer", every_minutes: 90 }], condition_summary: "Timer", min_gap_minutes: 15,
        target: { kind: "new_chat" }, workflow_id: "default", model_id: "", run_spend_limit_nano_usd: 2e9,
        allow_unpriced: false, daily_run_cap: 8, time_zone: "UTC", state: "enabled", revision: 1,
        created_at, updated_at: created_at,
      });
    }
  }, project.id);
  const stage = page.getByTestId("project-running-view");
  await sizeActivity(stage, 560, 744);
  const edit = stage.getByTestId("standing-watch-edit-24");
  await expect(edit).toHaveCount(0);
  await sizeActivity(stage, 561, 744);
  await expect(edit).toBeVisible();
  await sizeActivity(stage, 560, 744);
  await expect(edit).toHaveCount(0);
  const scroll = stage.getByTestId("activity-list-viewport");
  const frame = stage.locator(".den-stage-activity-scroll");
  await expect(frame.locator(":scope > .os-scrollbar-vertical")).toHaveCount(1);
  await expect(scroll.locator(".os-scrollbar")).toHaveCount(0);
  const disclosure = stage.getByTestId("standing-watch-select-24");
  await disclosure.scrollIntoViewIfNeeded();
  await disclosure.focus();
  await disclosure.press("Enter");
  await expect(stage.getByTestId("standing-watch-history")).toBeVisible();
  const menu = stage.getByTestId("standing-watch-menu-24-trigger");
  await menu.focus();
  await expect(menu).toBeInViewport({ ratio: 1 });
  const y = await menu.evaluate(button => button.getBoundingClientRect().top);
  const before = await scroll.evaluate(viewport => viewport.scrollTop);
  expect(before).toBeGreaterThan(0);
  await menu.press("Enter");
  const menuEdit = page.getByTestId("standing-watch-edit-24");
  await expect(menuEdit).toBeVisible();
  await menuEdit.press("Enter");
  await expect(stage.getByTestId("standing-watch-name-input")).toBeFocused();
  await expect(scroll).toHaveCount(0);
  await expect(frame).toHaveCount(1);
  const editor = stage.getByTestId("standing-watch-editor");
  await expect(editor.locator(":scope > .den-stage-activity-footer")).toBeVisible();
  await sizeActivity(stage, 584, 744);
  await captureActivity(stage, info, "edit");
  await sizeActivity(stage, 560, 744);
  await page.evaluate(async projectId => {
    const store = await import(/* @vite-ignore */ String("/src/watches/watches-store.ts")) as typeof import("../../src/watches/watches-store.ts");
    const first = store.projectWatchesFor(projectId).standingWatches[0]!;
    store.upsertStandingWatchInStore({ ...first, watch_id: "0", created_at: new Date(0).toISOString() });
  }, project.id);
  await stage.getByTestId("standing-watch-editor-cancel").press("Enter");
  await expect(menu).toBeFocused();
  await expect(disclosure).toHaveAttribute("aria-expanded", "true");
  expect(await scroll.evaluate(viewport => viewport.scrollTop)).toBeGreaterThan(before);
  expect(Math.abs(await menu.evaluate(button => button.getBoundingClientRect().top) - y)).toBeLessThanOrEqual(1);
});

webE2e("Activity keeps the default editor on one page and wraps settings within the pane", async ({ page, request }, info) => {
  await page.setViewportSize({ width: 1800, height: 1000 });
  const project = await apiCreateProjectWithRoot(request, e2eTempDir(request, "watch-fields"), e2eUniqueLabel("Editor"));
  await gotoShell(page);
  await activateProject(page, project.id);
  await page.getByTestId("project-running-entry").click();
  const stage = page.getByTestId("project-running-view");
  await expect(stage.getByTestId("project-running-empty")).toBeVisible();
  const create = stage.getByTestId("activity-new-standing-watch");
  await sizeActivity(stage, 560, 744);
  await expect(create).toHaveAccessibleName("New standing watch");
  await expect(create.locator(".den-stage-activity-command__label")).toBeHidden();
  await sizeActivity(stage, 561, 744);
  await expect(create.locator(".den-stage-activity-command__label")).toBeVisible();
  await sizeActivity(stage, 584, 744);
  const aligned = await create.evaluate(button => {
    const icon = button.querySelector("svg")!.getBoundingClientRect();
    const label = button.querySelector("span")!.getBoundingClientRect();
    return Math.abs((icon.top + icon.bottom - label.top - label.bottom) / 2);
  });
  expect(aligned).toBeLessThanOrEqual(1);
  const header = stage.locator(".den-browse-chrome");
  const listHeight = await header.evaluate(el => el.getBoundingClientRect().height);
  await captureActivity(stage, info, "empty");
  await create.press("Enter");
  const name = stage.getByTestId("standing-watch-name-input");
  await expect(name).toBeFocused();
  const viewport = stage.getByTestId("activity-editor-viewport");
  const dimensions = () => viewport.evaluate(box => ({
    overflowX: box.scrollWidth - box.clientWidth, overflowY: box.scrollHeight - box.clientHeight,
    columns: Array.from(box.querySelectorAll<HTMLElement>(".den-stage-activity-group .den-stage-activity-columns"),
      grid => getComputedStyle(grid).gridTemplateColumns.split(" ").length),
  }));
  await expect.poll(dimensions).toEqual({ overflowX: 0, overflowY: 0, columns: [3, 3] });
  const edges = await stage.evaluate(pane => {
    const bounds = (selector: string) => pane.querySelector(selector)!.getBoundingClientRect();
    const input = bounds('[data-testid="standing-watch-name-input"]');
    return [
      input.left - bounds(".den-stage-back, .den-stage-activity-title").left,
      input.left - bounds(".den-stage-activity-group legend").left,
      input.right - bounds('[data-testid="standing-watch-editor-save"]').right,
    ];
  });
  for (const edge of edges) expect(Math.abs(edge)).toBeLessThanOrEqual(1);
  expect(await header.evaluate(el => el.getBoundingClientRect().height)).toBe(listHeight);
  const controls = viewport.locator(".den-stage-activity-group .den-stage-activity-columns :is(.den-select__trigger, input)");
  const widths = await controls.evaluateAll(elements => elements.map(el => el.getBoundingClientRect().width));
  expect(widths).toHaveLength(6);
  expect(Math.max(...widths) - Math.min(...widths)).toBeLessThanOrEqual(1);
  await captureActivity(stage, info, "new");
  await page.emulateMedia({ reducedMotion: "reduce", colorScheme: "dark" });
  await expect(page.locator("html")).toHaveAttribute("data-den-appearance", "dark");
  await captureActivity(stage, info, "new-dark");
  await stage.getByRole("button", { name: /Run settings/ }).press("Enter");
  for (const width of [360, 320, 900]) {
    await sizeActivity(stage, width, 480);
    const last = stage.getByLabel(/Allow unpriced models/);
    await last.focus();
    await expect(last).toBeFocused();
    await expect.poll(async () => (await dimensions()).overflowX).toBe(0);
    await expect.poll(() => stage.evaluate(pane => {
      const control = pane.querySelector('input[type="checkbox"]')!.closest("label")!.getBoundingClientRect();
      const editor = pane.querySelector('[data-testid="activity-editor-viewport"]')!.getBoundingClientRect();
      const footer = pane.querySelector(".den-stage-activity-footer")!.getBoundingClientRect();
      return control.top >= editor.top && control.bottom <= footer.top && footer.bottom <= pane.getBoundingClientRect().bottom + 1;
    })).toBe(true);
    await viewport.evaluate(element => { element.scrollTop = 0; });
    const before = await activityGeometry(stage);
    await viewport.evaluate(element => { element.scrollTop = element.scrollHeight; });
    const after = await activityGeometry(stage);
    expect(after.viewport!.scrollTop).toBeGreaterThan(before.viewport!.scrollTop);
    expect(after.chrome).toEqual(before.chrome);
    expect(after.footer).toEqual(before.footer);
    expect(after.lastField!.y + after.lastField!.height).toBeLessThanOrEqual(after.footer!.y);
    await captureActivity(stage, info, "settings-" + width, before);
  }
  await sizeActivity(stage, 320, 480);
  await stage.getByTestId("standing-watch-editor-save").press("Enter");
  const error = stage.getByTestId("standing-watch-editor-error");
  await expect(error).toBeInViewport({ ratio: 1 });
  await expect(name).toBeFocused();
  await expect(name).toBeInViewport({ ratio: 1 });
  await expect(name).toHaveAttribute("aria-describedby", await error.evaluate(el => el.id));
  await captureActivity(stage, info, "validation-320");
});
