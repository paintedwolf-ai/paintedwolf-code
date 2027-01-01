import { expect, type Locator } from "@playwright/test";
import type { WorkerTask } from "../src/api/types.ts";
import { apiJson, bootstrapChatSession, sendChatPrompt, settledChatSessionId, webE2e } from "./helpers.ts";
import { manualHarnessTools } from "./manual-harness-tools.ts";

const WORKERS = ["scratch-notes", "scratch-figures"] as const;

webE2e("Files shows the chat's scratch and each worker's own", async ({ page, request }) => {
  webE2e.setTimeout(240_000);
  const project = await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    await sendChatPrompt(page, "Start two workers that each write one scratch file.");
    // Files stays open throughout: every row below has to appear by itself.
    await page.getByTestId("project-files-entry").click();
    const tree = page.getByTestId("files-tree");
    await expect(tree).toBeVisible();
    const openLabel = async (label: Locator) => {
      if (await label.getAttribute("aria-expanded") !== "true") await label.click();
      await expect(label).toHaveAttribute("aria-expanded", "true");
    };
    const folder = (name: string) => tree.locator(".den-files-tree__label--dir:not(.den-files-tree__label--workspace)").filter({ hasText: name });
    const rowNames = () => tree.locator(".den-files-tree__label").evaluateAll((labels) => labels.map((label) => label.textContent?.trim() ?? ""));
    const coordinator = manualHarnessTools(request, sessionId);
    await coordinator.completed(await coordinator.invoke("command", {
      command: "mkdir -p $scratch/clone/src && echo lead > $scratch/clone/src/report.md",
    }));
    await expect(folder("@scratch")).toHaveCount(1);
    await coordinator.completed(await coordinator.invoke("update_progress", { replace: [{ label: "Write scratch files" }] }));
    for (const name of WORKERS) {
      await coordinator.completed(await coordinator.invoke("task", {
        agent_type: "implementer", name, scope: { mode: "write" },
        brief: { goal: "Write one scratch file and one result file.", done_when: ["Each file holds one line."] },
      }));
      let childSessionId: string | undefined;
      await expect.poll(async () => {
        const { workers } = await apiJson<{ workers: WorkerTask[] }>(request, "GET", `/v1/workers?project_id=${project.id}&session_id=${sessionId}`);
        return childSessionId = workers.find((worker) => worker.worker_name === name)?.child_session_id;
      }, { timeout: 30_000 }).toBeTruthy();
      const worker = manualHarnessTools(request, childSessionId!);
      await worker.completed(await worker.invoke("command", { command: `echo ${name} > $scratch/report.md && echo ${name} > result-${name}.txt` }));
      await worker.completed(await worker.invoke("complete_leg", {
        leg_status: "complete", brief: "Wrote one scratch file and one result file.",
        verification: { method: "inspection", reason: "The command succeeded." },
      }));
    }

    // Only the lead's scratch is outside the project; no worker row is open yet.
    await expect(folder("@scratch")).toHaveCount(1);
    await openLabel(folder("@scratch"));
    await openLabel(folder("clone"));
    await expect(folder("src")).toHaveAttribute("aria-expanded", "false");

    for (const name of WORKERS) {
      const label = tree.getByTestId("files-tree-workspace-label").filter({ hasText: name });
      await openLabel(label);
      await expect.poll(async () => {
        const names = await rowNames();
        return names[names.findIndex((row) => row.startsWith(name)) + 1];
      }).toMatch(/^@scratch/);
      await expect(folder("@scratch")).toHaveCount(2);
      await openLabel(folder("@scratch").last());
      const file = tree.getByTestId("files-tree-file").filter({ hasText: "report.md" });
      await file.click();
      await expect(page.locator(".den-files-editor__document-stage").filter({ visible: true })).toContainText(name);
      await webE2e.info().attach(name, { body: await page.screenshot(), contentType: "image/png" });
      // One worker at a time keeps each file name unique on screen.
      await tree.getByRole("button", { name: `Collapse ${name}`, exact: true }).click();
      await expect(label).toHaveAttribute("aria-expanded", "false");
    }
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Harness reply." });
  }
});
