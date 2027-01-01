import { expect, type Page } from "@playwright/test";
import type { WorkerTask } from "../src/api/types.ts";
import { PRODUCT_TEXT_SCALES } from "../shared/app-state-types.ts";
import { apiJson, bootstrapChatSession, openBottomTab, sendChatPrompt, settledChatSessionId, webE2e } from "./helpers.ts";
import { manualHarnessTools } from "./manual-harness-tools.ts";

const QUESTION = "Should the report keep the three older sections, or may I replace them with the single summary table that the second reviewer asked for in the last round?";
const NAMES = ["notes-writer", "reviewer-of-the-generated-interface-definitions-and-consumers"] as const;

/** Where each part of a row lies, left to right, and which parts are shortened. */
function measureRows(page: Page) {
  return page.getByTestId("workers-tab-row").evaluateAll((rows) => rows.map((row) => {
    const select = row.querySelector(".den-workers-tab-select")!;
    const cancel = row.querySelector("[data-testid^=workers-tab-cancel]")!;
    const parts = [...select.children, cancel].map((part) => {
      const { left, right, top, bottom } = part.getBoundingClientRect();
      const shrinks = part.matches(".den-workers-tab-agent, .den-workers-tab-title, .den-workers-tab-approval");
      return { text: part.textContent, shrinks, left, right, top, bottom, clipped: part.scrollWidth > part.clientWidth };
    });
    const { left, right, top, bottom } = row.getBoundingClientRect();
    return { left, right, top, bottom, parts };
  }));
}

webE2e("rows of asking workers keep every part inside the row", async ({ page, request }) => {
  webE2e.setTimeout(240_000);
  const project = await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    await sendChatPrompt(page, "Start two workers that each ask one question.");
    const coordinator = manualHarnessTools(request, sessionId);
    await coordinator.completed(await coordinator.invoke("update_progress", { replace: [{ label: "Write the overview" }] }));
    for (const name of NAMES) {
      await coordinator.completed(await coordinator.invoke("task", {
        agent_type: "implementer", name, scope: { mode: "write" },
        brief: { goal: "Write the overview of every exported function and check each of its examples.", done_when: ["Every example was checked."] },
      }));
      let childSessionId: string | undefined;
      await expect.poll(async () => {
        const { workers } = await apiJson<{ workers: WorkerTask[] }>(request, "GET", `/v1/workers?project_id=${project.id}&session_id=${sessionId}`);
        return childSessionId = workers.find((worker) => worker.worker_name === name)?.child_session_id;
      }, { timeout: 30_000 }).toBeTruthy();
      const worker = manualHarnessTools(request, childSessionId!);
      await worker.completed(await worker.invoke("command", {
        command: `sqlite3 "$db/records.db" <<'SQL'\nINSERT INTO decision_requests(question) VALUES ('${QUESTION.replaceAll("'", "''")}');\nSQL`,
      }));
    }

    await openBottomTab(page, "workers");
    const states = page.getByTestId("workers-tab-state-detail");
    for (const width of [720, 1440]) {
      await page.setViewportSize({ width, height: 900 });
      for (const scale of [PRODUCT_TEXT_SCALES[0], PRODUCT_TEXT_SCALES.at(-1)!]) {
        await page.evaluate((value) => document.documentElement.style.setProperty("--den-text-scale", String(value)), scale);
        await expect(states).toHaveText(NAMES.map(() => `Asking: ${QUESTION}`), { timeout: 30_000 });
        await expect(async () => {
          for (const row of await measureRows(page)) {
            const where = `${row.parts[0]!.text} at ${width}px, text ${scale}`;
            let edge = row.left;
            for (const part of row.parts) {
              expect(part.left, `${where}: "${part.text}" starts after the part before it`).toBeGreaterThanOrEqual(edge - 0.5);
              expect(part.top, `${where}: "${part.text}" stays on the row's line`).toBeGreaterThanOrEqual(row.top - 0.5);
              expect(part.bottom, `${where}: "${part.text}" stays on the row's line`).toBeLessThanOrEqual(row.bottom + 0.5);
              if (part.shrinks) expect(part.right - part.left, `${where}: "${part.text}" is readable`).toBeGreaterThan(24);
              if (!part.shrinks || part.text === NAMES[0]) expect(part.clipped, `${where}: "${part.text}" is whole`).toBe(false);
              edge = part.right;
            }
            expect(edge, `${where}: the last part ends inside the row`).toBeLessThanOrEqual(row.right + 0.5);
          }
        }).toPass({ timeout: 10_000 });
      }
    }

    // Keyboard focus shows the whole line that the row had to shorten.
    await page.setViewportSize({ width: 720, height: 900 });
    await page.getByTestId("workers-tab-row").filter({ hasText: NAMES[0] }).locator(".den-workers-tab-select").focus();
    await expect(page.getByRole("tooltip")).toContainText(QUESTION);
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Harness reply." });
  }
});
