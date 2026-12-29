import { expect } from "@playwright/test";
import {
  activateProject,
  apiFindHarnessProject,
  apiGetActiveWorkflowRun,
  openNewChatSession,
  openWorkflowsTab,
  waitHarnessConnected,
  webE2e,
} from "./helpers.ts";

async function sendWorkflowPrompt(page: import("@playwright/test").Page, trigger: string) {
  await page.evaluate(async (cmd) => {
    const h = (
      window as unknown as {
        __harness: {
          sendPrompt: (text: string) => Promise<{ ok: boolean }>;
        };
      }
    ).__harness;
    const sent = await h.sendPrompt(`${cmd} Run this workflow against the current project.`);
    if (!sent.ok) throw new Error("workflow prompt could not be sent");
  }, trigger);
}

const demoTriggers: { trigger: string; workflowId: string }[] = [
  { trigger: "/security-survey", workflowId: "security-survey" },
  { trigger: "/recon", workflowId: "recon-pack" },
  { trigger: "/bugbash", workflowId: "bugbash" },
  { trigger: "/options", workflowId: "options" },
];

webE2e.describe("demo workflow smoke", () => {
  for (const spec of demoTriggers) {
    webE2e(`${spec.trigger} starts catalog run from harness`, async ({ page, request }) => {
      await page.goto("/");
      await waitHarnessConnected(page);
      const project = await apiFindHarnessProject(request);
      await activateProject(page, project.id);
      const sessionId = await openNewChatSession(page);
      expect(sessionId).toBeTruthy();

      await sendWorkflowPrompt(page, spec.trigger);

      let runId = "";
      await expect.poll(async () => {
        const active = await apiGetActiveWorkflowRun(request, sessionId);
        runId = active.id ?? "";
        return active.workflow_id;
      }, { timeout: 60_000 }).toBe(spec.workflowId);
      expect(runId).toBeTruthy();

      const transcriptRun = page.locator(
        `[data-testid="den-chat-span-run"][data-workflow-run-id="${runId}"]`,
      );
      await expect(transcriptRun).toHaveCount(1, { timeout: 30_000 });
      const transcriptRunText = (await transcriptRun.textContent())?.trim() ?? "";

      await openWorkflowsTab(page);
      const activeRow = page.getByTestId("workflow-active-row");
      await expect(activeRow).toBeVisible({ timeout: 30_000 });
      const activeName = (await activeRow.locator(".den-workflows-tab__run-name").textContent())?.trim() ?? "";
      expect(activeName).toBeTruthy();
      expect(transcriptRunText).toContain(activeName);
      // Clicking the active row jumps back to the matching transcript run, distinct from history rows.
      await activeRow.locator(".den-workflows-tab__run-head").click();
      await expect(transcriptRun).toBeVisible({ timeout: 15_000 });
    });
  }
});
