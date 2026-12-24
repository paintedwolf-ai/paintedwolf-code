import { expect, type APIRequestContext } from "@playwright/test";
import type { WorkerTask } from "../src/api/types.ts";
import { apiJson, bootstrapChatSession, openBottomTab, sendChatPrompt, settledChatSessionId, webE2e } from "./helpers.ts";
import { manualHarnessTools, shellWord } from "./manual-harness-tools.ts";

const WORKER = "parts";

webE2e("a worker carries on by itself until a person stops it", async ({ page, request }) => {
  webE2e.setTimeout(240_000);
  const project = await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  const rounds = async (api: APIRequestContext) => (await apiJson<{ workers: WorkerTask[] }>(
    api, "GET", `/v1/workers?project_id=${project.id}&session_id=${sessionId}`,
  )).workers.filter((row) => row.worker_name === WORKER);
  const round = async (ordinal: number) => (await rounds(request)).find((row) => row.round === ordinal);

  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    await sendChatPrompt(page, "Start a worker that delivers in parts.");
    const coordinator = manualHarnessTools(request, sessionId);
    await coordinator.completed(await coordinator.invoke("update_progress", { replace: [{ label: "Write the parts" }] }));
    await coordinator.completed(await coordinator.invoke("task", {
      agent_type: "implementer", name: WORKER, scope: { mode: "write" },
      brief: { goal: "Write the parts.", done_when: ["Every part is written."] },
    }));
    await expect.poll(async () => (await round(1))?.child_session_id).toBeTruthy();
    const worker = manualHarnessTools(request, (await round(1))!.child_session_id!);
    for (const part of [1, 2]) {
      const file = `part-${part}.md`;
      const line = `Written as part number ${part}`;
      await worker.completed(await worker.invoke("command", { command: `printf '%s\\n' ${shellWord(line)} > ${shellWord(file)}` }));
      await worker.completed(await worker.invoke("command", { command: `cat ${shellWord(file)}` }));
      await worker.completed(await worker.invoke("complete_leg", {
        leg_status: "partial", brief: `Wrote ${file}; more parts remain.`,
        findings: [{ path: file, line: 1, excerpt: line }],
        verification: { method: "inspection", reason: `Read ${file} back.` },
      }));
      // Nothing but the worker's own report starts the next round.
      await expect.poll(async () => (await round(part + 1))?.status, { timeout: 60_000 }).toBe("running");
    }

    const open = (await round(3))!;
    await openBottomTab(page, "workers");
    const row = page.getByTestId("workers-tab-row");
    await expect(row).toHaveCount(1);
    await expect(row).toHaveAttribute("data-job-id", open.id);
    await row.locator("button.den-workers-tab-select").click();
    const drawer = page.getByTestId("worker-transcript");
    await expect(drawer.getByTestId("worker-results-ahead")).toBeVisible();
    await page.getByTestId("workers-drawer-close").click();
    await expect(drawer).toHaveCount(0);
    const stop = page.getByTestId(`workers-tab-stop-${open.id}`);
    await expect(stop).toBeVisible();
    await stop.click();
    await expect(stop).toHaveCount(0, { timeout: 30_000 });
    await expect.poll(async () => (await round(3))?.status).toBe("canceled");
    // A press that arrives after the stop finds the worker stopped, which is no error.
    const again = await apiJson<{ worker_name: string }>(request, "POST", `/v1/workers/${open.worker_record_id}/stop`, undefined);
    expect(again.worker_name).toBe(WORKER);
    expect(await rounds(request)).toHaveLength(3);

    await row.locator("button.den-workers-tab-select").click();
    await expect(drawer.getByTestId("worker-history-round")).toHaveCount(3, { timeout: 30_000 });
    await expect(drawer.getByTestId("worker-round-started-by")).toHaveCount(2);
    await expect(drawer.getByTestId("worker-round-next")).toHaveCount(2);
    await expect(drawer.getByTestId("worker-results-ahead")).toHaveCount(0);
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Harness reply." });
  }
});
