import { expect } from "@playwright/test";
import { activateProject, apiCreateProjectWithRoot, e2eTempDir, e2eUniqueLabel, gotoShell, webE2e } from "../helpers.ts";

webE2e("Activity restores the viewport and keyboard origin after rows arrive", async ({ page, request }) => {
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
  const scroll = stage.getByTestId("activity-list-viewport");
  const frame = stage.locator(".activity-scroll");
  await expect(frame.locator(":scope > .os-scrollbar-vertical")).toHaveCount(1);
  await expect(scroll.locator(".os-scrollbar")).toHaveCount(0);
  const disclosure = stage.getByTestId("standing-watch-select-24");
  await disclosure.focus();
  await disclosure.press("Enter");
  await expect(stage.getByTestId("standing-watch-history")).toBeVisible();
  const menu = stage.getByTestId("standing-watch-menu-24-trigger");
  await menu.focus();
  const y = await menu.evaluate(button => button.getBoundingClientRect().top);
  const before = await scroll.evaluate(viewport => viewport.scrollTop);
  expect(before).toBeGreaterThan(0);
  await menu.press("Enter");
  await page.getByTestId("standing-watch-edit-24").press("Enter");
  await expect(stage.getByTestId("standing-watch-name-input")).toBeFocused();
  await expect(scroll).toHaveCount(0);
  await expect(frame).toHaveCount(1);
  const editor = stage.getByTestId("standing-watch-editor");
  await expect(editor.locator(":scope > .activity-footer")).toBeVisible();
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

webE2e("Activity keeps the default editor on one page and wraps settings within the pane", async ({ page, request }) => {
  await page.setViewportSize({ width: 1800, height: 1000 });
  const project = await apiCreateProjectWithRoot(request, e2eTempDir(request, "watch-fields"), e2eUniqueLabel("Editor"));
  await gotoShell(page);
  await activateProject(page, project.id);
  await page.getByTestId("project-running-entry").click();
  const stage = page.getByTestId("project-running-view");
  await expect(stage.getByTestId("project-running-empty")).toBeVisible();
  const resize = async (width: number, height: number) => {
    await stage.evaluate(async (pane, bounds) => {
      await document.fonts.ready;
      Object.assign(pane.style, { width: bounds.width + "px", height: bounds.height + "px", flex: "none" });
    }, { width, height });
    await expect.poll(() => stage.evaluate(pane => ({
      width: pane.clientWidth, height: pane.clientHeight,
      narrow: pane.getAttribute("data-browse-band")?.split(" ").includes("max-560") ?? false,
    }))).toEqual({ width, height, narrow: width <= 560 });
  };
  const create = stage.getByTestId("activity-new-standing-watch");
  await resize(560, 744);
  await expect(create).toHaveAccessibleName("New standing watch");
  await expect(create.locator(".activity-command__label")).toBeHidden();
  await resize(561, 744);
  await expect(create.locator(".activity-command__label")).toBeVisible();
  await resize(584, 744);
  await create.press("Enter");
  const name = stage.getByTestId("standing-watch-name-input");
  await expect(name).toBeFocused();
  const viewport = stage.getByTestId("activity-editor-viewport");
  const dimensions = () => viewport.evaluate(box => ({
    overflowX: box.scrollWidth - box.clientWidth, overflowY: box.scrollHeight - box.clientHeight,
    columns: Array.from(box.querySelectorAll<HTMLElement>(".activity-group .activity-columns"),
      grid => getComputedStyle(grid).gridTemplateColumns.split(" ").length),
  }));
  await expect.poll(dimensions).toEqual({ overflowX: 0, overflowY: 0, columns: [3, 3] });
  const edges = await stage.evaluate(pane => {
    const bounds = (selector: string) => pane.querySelector(selector)!.getBoundingClientRect();
    const input = bounds('[data-testid="standing-watch-name-input"]');
    return [
      input.left - bounds(".den-stage-back, .activity-title").left,
      input.left - bounds(".activity-group legend").left,
      input.right - bounds('[data-testid="standing-watch-editor-save"]').right,
    ];
  });
  for (const edge of edges) expect(Math.abs(edge)).toBeLessThanOrEqual(1);
  await stage.getByRole("button", { name: /Run settings/ }).press("Enter");
  for (const width of [360, 320, 900]) {
    await resize(width, 480);
    const last = stage.getByLabel(/Allow unpriced models/);
    await last.focus();
    await expect(last).toBeFocused();
    await expect.poll(async () => (await dimensions()).overflowX).toBe(0);
    await expect.poll(() => stage.evaluate(pane => {
      const control = pane.querySelector('input[type="checkbox"]')!.getBoundingClientRect();
      const footer = pane.querySelector(".activity-footer")!.getBoundingClientRect();
      return control.bottom <= footer.top && footer.bottom <= pane.getBoundingClientRect().bottom + 1;
    })).toBe(true);
  }
});
