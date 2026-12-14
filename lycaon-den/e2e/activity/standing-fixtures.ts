import { realpathSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { expect, type APIRequestContext, type Page } from "@playwright/test";
import type { ProjectWatchListResponse, StandingWatch } from "../../src/api/types.ts";
import {
  activateProject, apiAttachProjectRoot, apiConfig, apiCreateProjectWithRoot,
  apiJson, apiPostPrompt, e2eTempDir, e2eUniqueLabel, expectShellReady, gotoShell,
} from "../helpers.ts";
import { manualHarnessTools } from "../manual-harness-tools.ts";

export async function projectWithFolders(request: APIRequestContext) {
  const project = await apiCreateProjectWithRoot(request, e2eTempDir(request, "primary"), e2eUniqueLabel("Reports"));
  const folder = e2eTempDir(request, "reports");
  writeFileSync(join(folder, "status.txt"), "ready\n");
  const updated = await apiAttachProjectRoot(request, project.id, folder, "reports");
  const reports = updated.roots.find(root => root.label === "reports")!;
  expect(realpathSync(reports.path)).toBe(realpathSync(folder));
  return { project: updated, reports };
}

export async function openActivity(page: Page, projectId: string, navigation: "open" | "reload" = "open") {
  if (navigation === "reload") {
    await page.reload();
    await expectShellReady(page);
  } else {
    await gotoShell(page);
  }
  await activateProject(page, projectId);
  await page.getByTestId("project-running-entry").press("Enter");
  const stage = page.getByTestId("project-running-view");
  await expect(stage).toBeVisible();
  return stage;
}

export function readWatches(request: APIRequestContext, projectId: string) {
  return apiJson<ProjectWatchListResponse>(request, "GET", `/v1/projects/${projectId}/watches`);
}

export async function perProjectWatch(request: APIRequestContext, projectId: string, name: string) {
  const list = await readWatches(request, projectId);
  return list.watches.find(row => row.standing_watch?.name === name)?.standing_watch;
}

export function seedTimer(request: APIRequestContext, projectId: string, name: string) {
  return apiJson<StandingWatch>(request, "POST", `/v1/projects/${projectId}/watches`, {
    name, prompt: "Check the fixture status.", conditions: [{ kind: "timer", every_minutes: 120 }],
    allow_unpriced: true, time_zone: "UTC", daily_run_cap: 3, run_spend_limit_nano_usd: 100_000_000,
  });
}

// Only called on the disposable project owned by the current webE2e fixture.
export async function clearStandingWatches(request: APIRequestContext, projectId: string) {
  const { apiUrl, token } = apiConfig();
  const list = await readWatches(request, projectId);
  for (const { standing_watch: watch } of list.watches) {
    if (!watch) continue;
    const response = await request.delete(
      `${apiUrl}/v1/projects/${projectId}/watches/${watch.watch_id}?revision=${watch.revision}`,
      { headers: { Authorization: `Bearer ${token}` } },
    );
    expect(response.status(), await response.text()).toBe(204);
  }
}

export async function proposeTimer(request: APIRequestContext, sessionId: string, name: string, replaces?: string) {
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    const response = await apiPostPrompt(request, sessionId, { text: "Schedule checks of this synthetic project." });
    expect(response.ok(), await response.text()).toBe(true);
    const driver = manualHarnessTools(request, sessionId);
    const id = await driver.invoke("watch", {
      conditions: [{ kind: "timer", delay_ms: 3_600_000 }],
      repeat: true, delivery: "collect",
      standing: { name, prompt: "Report the latest fixture status.", replaces },
    });
    const content = await driver.completed(id);
    const result = JSON.parse(content.slice(content.indexOf("{"))) as { handle: string };
    expect(result.handle).toBeTruthy();
    const pending = await apiJson<{ pending: boolean; id: string }>(
      request, "GET", `/harness/llm/pending?wait=30000&session_id=${sessionId}`,
    );
    expect(pending.pending).toBe(true);
    await apiJson(request, "POST", "/harness/llm/respond", {
      id: pending.id, content: "The proposed schedule is ready for review.", tool_calls: [],
    });
    return result.handle;
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Done." });
  }
}
