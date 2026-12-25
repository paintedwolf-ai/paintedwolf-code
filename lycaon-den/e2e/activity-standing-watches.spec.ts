import { sizeActivity } from "./activity/geometry.ts";
import type { WatchRun, WatchRunListResponse } from "../src/api/types.ts";
import { expect, type Locator, type Page } from "@playwright/test";
import {
  apiConfig, apiJson, bootstrapActiveProject, bootstrapChatSession, e2eTempDir, e2eUniqueLabel,
  liveChatStage, settledChatSessionId, waitForSessionReady, webE2e,
} from "./helpers.ts";
import {
  clearStandingWatches, openActivity, perProjectWatch, projectWithFolders,
  proposeTimer, readWatches, seedTimer,
} from "./activity/standing-fixtures.ts";

// The editor includes the settings disclosure and nested field controls.
// Traverse the real tab order and stop after one bounded set of controls.
async function tabTo(page: Page, target: Locator) {
  await expect(target).toBeVisible();
  for (let index = 0; index < 40; index++) {
    if (await target.evaluate(node => node === document.activeElement)) return;
    await page.keyboard.press("Tab");
  }
  await expect(target).toBeFocused();
}

async function allowMockModel(page: Page, editor: Locator, chat?: string) {
  const settings = editor.getByRole("button", { name: /Run settings/ });
  if (await settings.getAttribute("aria-expanded") !== "true") {
    await tabTo(page, settings);
    await page.keyboard.press("Enter");
  }
  if (chat) {
    const target = editor.getByLabel("Target", { exact: true });
    await tabTo(page, target);
    await page.keyboard.press("Enter");
    await page.keyboard.press("End");
    await page.keyboard.press("Enter");
    await expect(target).toContainText("Existing chat");
    const id = editor.getByLabel("Session ID");
    await tabTo(page, id);
    await page.keyboard.type(chat);
    await expect(id).toHaveValue(chat);
  }
  const allow = editor.getByRole("checkbox", { name: /Allow unpriced/ });
  if (!(await allow.isChecked())) {
    await tabTo(page, allow);
    await page.keyboard.press("Space");
  }
  await expect(allow).toBeChecked();
}

async function save(page: Page, editor: Locator) {
  const button = editor.getByTestId("standing-watch-editor-save");
  await expect(button).toBeEnabled();
  await tabTo(page, button);
  await page.keyboard.press("Enter");
  await expect(editor).toHaveCount(0);
}

webE2e.describe("Activity standing watches", () => {
  webE2e("saves and cancels by keyboard in a timer-only project", async ({ page, request }) => {
    // Creating a chat requires a primary root. Keep a usable target after detaching the last folder.
    const project = await bootstrapActiveProject(page, request, e2eTempDir(request, "timer"), e2eUniqueLabel("Timers"));
    const chat = await settledChatSessionId(page);
    await waitForSessionReady(request, chat);
    const { apiUrl, token } = apiConfig();
    const detached = await request.delete(`${apiUrl}/v1/projects/${project.id}/roots/${project.roots[0]!.id}`, {
      headers: { Authorization: `Bearer ${token}` },
    });
    expect(detached.ok(), await detached.text()).toBeTruthy();
    try {
      await page.getByTestId("project-running-entry").press("Enter");
      const stage = page.getByTestId("project-running-view");
      const create = stage.getByTestId("activity-new-standing-watch");
      await expect(create).toBeEnabled();
      await create.press("Enter");
      const editor = stage.getByTestId("standing-watch-editor");
      const name = editor.getByTestId("standing-watch-name-input");
      await expect(name).toBeFocused();
      await page.keyboard.type("Timer checks");
      await page.keyboard.press("Tab");
      await expect(editor.getByTestId("standing-watch-prompt-input")).toBeFocused();
      await page.keyboard.type("Check status.");
      await page.keyboard.press("Enter");
      await page.keyboard.type("Report changes.");
      await expect(editor.getByLabel("Condition 1 interval minutes")).toHaveValue("60");
      await allowMockModel(page, editor, chat);
      await save(page, editor);
      const stored = await perProjectWatch(request, project.id, "Timer checks");
      expect(stored).toMatchObject({
        prompt: "Check status.\nReport changes.", daily_run_cap: 8, min_gap_minutes: 15,
        run_spend_limit_nano_usd: 2_000_000_000, allow_unpriced: true, target: { kind: "existing_chat", session_id: chat },
        conditions: [{ kind: "timer", every_minutes: 60 }],
      });
      await expect(stage.getByTestId(`standing-watch-row-${stored!.watch_id}`)).toBeVisible();
      await create.press("Enter");
      await expect(name).toBeFocused();
      await tabTo(page, editor.getByTestId("standing-watch-editor-cancel"));
      await page.keyboard.press("Enter");
      await expect(editor).toHaveCount(0);
      await expect(create).toBeFocused();
      expect((await readWatches(request, project.id)).watches).toHaveLength(1);
    } finally {
      await clearStandingWatches(request, project.id);
    }
  });

  webE2e("keeps the second folder binding through narrow layout, edits and reload", async ({ page, request }) => {
    await page.setViewportSize({ width: 1800, height: 1000 });
    const { project, reports } = await projectWithFolders(request);
    try {
      const existing = await seedTimer(request, project.id, "Existing checks");
      const stage = await openActivity(page, project.id);
      await expect(stage.getByTestId(`standing-watch-row-${existing.watch_id}`)).toBeVisible();
      await stage.getByTestId("activity-new-standing-watch").click();
      const editor = stage.getByTestId("standing-watch-editor");
      await editor.getByTestId("standing-watch-name-input").fill("Report changes");
      await editor.getByTestId("standing-watch-prompt-input").fill("Read the report.");
      await editor.getByLabel("Condition 1 kind").click();
      await page.getByRole("option", { name: "File change" }).click();
      await editor.getByLabel("Condition 1 folder").click();
      await page.getByRole("option", { name: /^reports ·/ }).click();
      await editor.getByLabel("Condition 1 file path").fill("status.txt");
      await sizeActivity(stage, 360, 744);
      await expect(editor.getByLabel("Condition 1 folder")).toContainText("reports");
      await allowMockModel(page, editor);
      await save(page, editor);
      const stored = await perProjectWatch(request, project.id, "Report changes");
      expect(stored?.conditions).toMatchObject([{ kind: "file_change", root_id: reports.id, path: "status.txt" }]);
      const id = stored!.watch_id;
      await stage.getByTestId(`standing-watch-menu-${id}-trigger`).click();
      await page.getByTestId(`standing-watch-edit-${id}`).click();
      await expect(editor.getByLabel("Condition 1 folder")).toContainText("reports");
      await editor.getByTestId("standing-watch-prompt-input").fill("Summarize changes.");
      await save(page, editor);
      const refreshed = await openActivity(page, project.id, "reload");
      await expect(refreshed.getByTestId(`standing-watch-row-${id}`)).toBeVisible();
      const after = await perProjectWatch(request, project.id, "Report changes");
      expect(after).toMatchObject({ watch_id: id, prompt: "Summarize changes.", conditions: stored!.conditions });
      expect(after!.revision).toBeGreaterThan(stored!.revision);
    } finally {
      await clearStandingWatches(request, project.id);
    }
  });

  for (const surface of ["chat", "activity", "editor"] as const) {
    webE2e(`keeps a separate live proposal from ${surface}`, async ({ page, request }) => {
      webE2e.setTimeout(120_000);
      const project = await bootstrapChatSession(page, request);
      const sid = await settledChatSessionId(page);
      try {
        const basis = surface === "editor" ? undefined : await seedTimer(request, project.id, "Earlier schedule");
        const name = e2eUniqueLabel("Hourly review");
        const handle = await proposeTimer(request, sid, name, basis?.watch_id);
        await expect(page.getByTestId(`watch-proposal-card-${handle}`)).toBeVisible();
        if (surface === "activity") {
          await page.getByTestId("project-running-entry").click();
          await page.getByTestId(`activity-proposal-keep-${handle}`).click();
        } else if (surface === "chat") {
          await page.getByTestId(`watch-proposal-keep-${handle}`).click();
        } else {
          await page.getByTestId(`watch-proposal-edit-${handle}`).click();
          const editor = page.getByTestId("standing-watch-editor");
          await expect(editor.getByTestId("standing-watch-name-input")).toHaveValue(name);
          await editor.getByTestId("standing-watch-prompt-input").fill("Report only regressions.");
          await allowMockModel(page, editor);
          await save(page, editor);
        }
        await expect.poll(async () => (await perProjectWatch(request, project.id, name))?.state).toBe("enabled");
        const result = await readWatches(request, project.id);
        const watches = result.watches.flatMap(row => row.standing_watch ? [row.standing_watch] : []);
        expect(watches).toHaveLength(1);
        expect(watches[0]).toMatchObject({
          name, prompt: basis ? "Report the latest fixture status." : "Report only regressions.",
          conditions: [{ kind: "timer", every_minutes: 60 }], target: { kind: "new_chat" },
          daily_run_cap: basis ? 3 : 8, allow_unpriced: true,
          run_spend_limit_nano_usd: basis ? 100_000_000 : 2_000_000_000,
        });
        if (basis) {
          expect(watches[0]!.watch_id).toBe(basis.watch_id);
          expect(watches[0]!.revision).toBeGreaterThan(basis.revision);
        }
        expect(result.watches.some(row => row.agent_watch?.handle === handle && row.agent_watch.state === "live")).toBe(false);
        if (surface === "editor") {
          const kept = watches[0]!;
          const path = `/v1/projects/${project.id}/watches/${kept.watch_id}`;
          const run = await apiJson<WatchRun>(request, "POST", `${path}/run`, { revision: kept.revision });
          expect(run).toMatchObject({ watch_id: kept.watch_id, spend_limit_nano_usd: kept.run_spend_limit_nano_usd });
          const readRun = async () =>
            (await apiJson<WatchRunListResponse>(request, "GET", `${path}/runs`)).runs.find(row => row.run_id === run.run_id);
          await expect.poll(async () => (await readRun())?.status, { timeout: 60_000 }).toBe("completed");
          const chat = (await readRun())!.session_id;
          expect(chat).toBeTruthy();
          expect(chat).not.toBe(sid);
          const activity = await openActivity(page, project.id);
          const disclosure = activity.getByTestId(`standing-watch-select-${kept.watch_id}`);
          if (await disclosure.getAttribute("aria-expanded") !== "true") await disclosure.click();
          await activity.getByTestId(`standing-watch-history-chat-${run.run_id}`).click();
          await expect.poll(
            () => liveChatStage(page).getByTestId("chat-stream").evaluateAll(streams =>
              streams.map(stream => stream.getAttribute("data-session-id")),
            ),
            { timeout: 60_000 },
          ).toEqual([chat]);
        }
      } finally {
        await clearStandingWatches(request, project.id);
      }
    });
  }
});
