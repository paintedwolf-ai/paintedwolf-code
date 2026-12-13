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
