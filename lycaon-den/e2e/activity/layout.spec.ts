import { expect } from "@playwright/test";
import type { AgentWatch, StandingWatch } from "../../src/api/types.ts";
import { activateProject, apiCreateProjectWithRoot, e2eTempDir, e2eUniqueLabel, gotoShell, webE2e } from "../helpers.ts";
import { captureActivity, sizeActivity } from "./geometry.ts";

webE2e("Populated Activity and proposal review keep their inset and controls at narrow widths", async ({ page, request }, info) => {
  await page.setViewportSize({ width: 1800, height: 1000 });
  await page.emulateMedia({ reducedMotion: "reduce", colorScheme: "light" });
  const project = await apiCreateProjectWithRoot(request, e2eTempDir(request, "layout"), e2eUniqueLabel("Layout"));
  const created_at = new Date().toISOString();
  const common = {
    project_id: project.id, conditions: [{ kind: "timer" as const, every_minutes: 90 }],
    condition_summary: "Every 90 minutes", revision: 1, created_at, updated_at: created_at,
  };
  const standing: StandingWatch = {
    ...common, watch_id: "10000000-0000-4000-8000-000000000001", name: "Review release notes",
    prompt: "Review release notes", owner_person_id: "owner", workflow_id: "default",
    target: { kind: "new_chat" }, time_zone: "UTC", min_gap_minutes: 15,
    model_id: "", daily_run_cap: 8, run_spend_limit_nano_usd: 2e9, allow_unpriced: false, state: "enabled",
  };
  const proposal: AgentWatch = {
    ...common, watch_id: "10000000-0000-4000-8000-000000000002", handle: "watch-1",
    session_id: "10000000-0000-4000-8000-000000000003", owner_kind: "session", state: "live",
    delivery: "collect", derived: false, repeat: true, keepable: true,
    expires_at: new Date(Date.now() + 86400000).toISOString(),
    standing_draft: { name: "Review issue updates", prompt: "Summarize new issues." },
  };
  await page.route(`**/v1/sessions/${proposal.session_id}/watches`, route => route.fulfill({ json: { watches: [proposal] } }));
  await gotoShell(page);
  await activateProject(page, project.id);
  await page.getByTestId("project-blueprints-entry").click();
  const blueprints = page.getByTestId("project-blueprints-view").locator(".den-browse-stage");
  await expect(blueprints.getByTestId("project-blueprints-empty")).toBeVisible();
  await sizeActivity(blueprints, 584, 744);
  await blueprints.screenshot({ path: info.outputPath("activity-blueprints.png"), animations: "disabled" });
  const header = await blueprints.locator(".den-browse-chrome").evaluate(el => el.getBoundingClientRect().height);
  await page.getByTestId("project-running-entry").click();
  const stage = page.getByTestId("project-running-view");
  await expect(stage.getByTestId("project-running-empty")).toBeVisible();
  const populate = (stress: boolean) => page.evaluate(async ({ standing, proposal, stress }) => {
    const store = await import(/* @vite-ignore */ String("/src/watches/watches-store.ts")) as typeof import("../../src/watches/watches-store.ts");
    store.upsertStandingWatchInStore(stress
      ? { ...standing, name: "Release notes " + "branch".repeat(10), revision: 2 } : standing);
    store.upsertAgentWatchInStore(proposal);
    const background = await import(/* @vite-ignore */ String("/src/project/project-background-store.ts")) as
      typeof import("../../src/project/project-background-store.ts");
    background.applyProjectBackgroundSnapshot(standing.project_id, {
      revision: stress ? 3 : 2,
      processes: [{
        project_id: standing.project_id, process_id: "layout", session_id: proposal.session_id,
        command: stress ? "check " + "path".repeat(18) : "bun run dev",
        working_dir: stress ? "source/" + "package".repeat(16) : "source/docs",
        session_title: "Release branch", session_archived: true,
        ports: ["127.0.0.1:5173", "127.0.0.1:3000"], running: true, started_at: standing.created_at,
      }],
    });
  }, { standing, proposal, stress });
  await populate(false);
  const editProposal = stage.getByTestId("activity-proposal-edit-watch-1");
  await expect(editProposal).toBeVisible();
  await expect(stage.getByTestId("project-running-stop-layout")).toBeEnabled();
  await sizeActivity(stage, 584, 744);
  await expect(stage.getByText(standing.name)).toBeVisible();
  expect(await stage.locator(".den-browse-chrome").evaluate(el => el.getBoundingClientRect().height)).toBe(header);
  await captureActivity(stage, info, "typical");
  await populate(true);
  await expect(stage.getByText(/branchbranch/)).toBeVisible();
  await captureActivity(stage, info, "populated");
  await page.screenshot({ path: info.outputPath("activity-adjacent.png"), animations: "disabled" });
  await page.emulateMedia({ reducedMotion: "reduce", colorScheme: "dark" });
  await expect(page.locator("html")).toHaveAttribute("data-den-appearance", "dark");
  await captureActivity(stage, info, "populated-dark");
  await page.emulateMedia({ reducedMotion: "reduce", colorScheme: "light" });
  await expect(page.locator("html")).toHaveAttribute("data-den-appearance", "light");
  for (const width of [561, 560, 360, 320, 900]) {
    await sizeActivity(stage, width, 480);
    await captureActivity(stage, info, "rows-" + width);
  }
  await sizeActivity(stage, 584, 744);
  await editProposal.press("Enter");
  const name = stage.getByTestId("standing-watch-name-input");
  await expect(name).toBeFocused();
  await expect(name).toHaveValue(proposal.standing_draft!.name);
  await captureActivity(stage, info, "keep");
  await page.emulateMedia({ reducedMotion: "reduce", colorScheme: "dark" });
  await expect(page.locator("html")).toHaveAttribute("data-den-appearance", "dark");
  await page.evaluate(() => { document.documentElement.style.fontSize = "21px"; });
  await sizeActivity(stage, 320, 480);
  await captureActivity(stage, info, "keep-dark-large");
});
