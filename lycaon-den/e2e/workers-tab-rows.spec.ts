import { expect, type Page } from "@playwright/test";
import type { BoardView, BoardWorker, WorkerTask } from "../src/api/types.ts";
import { PRODUCT_TEXT_SCALES } from "../shared/app-state-types.ts";
import { bootstrapChatSession, openBottomTab, webE2e } from "./helpers.ts";

const QUESTION = "Should the report keep the three older sections, or may I replace them with the single summary table that the second reviewer asked for in the last round of comments on the draft?";
const LONG_NAME = "reviewer-of-the-generated-interface-definitions-and-their-consumers";

type RowCase = { id: string; name: string; task?: Partial<WorkerTask>; board?: Partial<BoardWorker> };

const ROWS: readonly RowCase[] = [
  { id: "11111111-1111-4111-8111-111111111111", name: "notes-writer", board: { state: "asking", question: QUESTION } },
  { id: "22222222-2222-4222-8222-222222222222", name: "parser", task: { parked_reason: "waits until the nightly build of the parser has finished and its results can be downloaded from the shared folder" } },
  { id: "33333333-3333-4333-8333-333333333333", name: "builder", task: { status: "failed", error: "The worker used every turn and both closing attempts, but the model did not finish its summary before the time limit, so nothing was delivered." } },
  { id: "44444444-4444-4444-8444-444444444444", name: LONG_NAME, board: { state: "asking", question: QUESTION } },
  { id: "55555555-5555-4555-8555-555555555555", name: LONG_NAME },
  { id: "66666666-6666-4666-8666-666666666666", name: "short", task: { brief: "Count" } },
];

async function installRoster(page: Page) {
  let projectId = "";
  let sessionId = "";
  const workers = (): WorkerTask[] => ROWS.map((row) => ({
    id: row.id, label: row.name, worker_name: row.name, agent_type: "implementer", project_id: projectId, parent_session_id: sessionId,
    status: "running", brief: "Write the overview of every exported function and check each of its examples", round: 1,
    tool_loops_used: 42, tool_calls_used: 128, created_at: "2026-12-01T11:00:00Z", ...row.task,
  }));
  const board = (): BoardWorker[] => ROWS.flatMap((row) => row.board
    ? [{ name: row.name, latest_job_id: row.id, agent_type: "implementer", round: 1, state: "working", ...row.board }] : []);
  await page.route("**/v1/sessions/*/bootstrap", async (route) => {
    const response = await route.fetch();
    const body = await response.json() as { session?: { id?: string; project_id?: string } };
    sessionId = body.session?.id ?? sessionId;
    projectId = body.session?.project_id ?? projectId;
    await route.fulfill({ response, json: { ...body, workers: workers() } });
  });
  await page.route("**/v1/workers**", async (route) => {
    if (route.request().method() !== "GET") return route.continue();
    await route.fulfill({ json: { workers: workers() } });
  });
  await page.route("**/v1/projects/*/board**", async (route) => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...await response.json() as BoardView, workers: board() } });
  });
}

/** Where each part of a row lies, left to right, and which parts are shortened. */
function measureRows(page: Page) {
  return page.getByTestId("workers-tab-row").evaluateAll((rows) => rows.map((row) => {
    const select = row.querySelector(".den-workers-tab-select")!;
    const cancel = row.querySelector("[data-testid^=workers-tab-cancel]");
    const parts = [...select.children, ...(cancel ? [cancel] : [])].map((part) => {
      const { left, right, top, bottom } = part.getBoundingClientRect();
      return { text: part.textContent, left, right, top, bottom, clipped: part.scrollWidth > part.clientWidth };
    });
    const box = row.getBoundingClientRect();
    return { id: (row as HTMLElement).dataset.jobId!, left: box.left, right: box.right, top: box.top, bottom: box.bottom, parts };
  }));
}

webE2e("worker rows keep every part inside the row with long names and states", async ({ page }) => {
  await installRoster(page);
  await bootstrapChatSession(page);
  await openBottomTab(page, "workers");
  await expect(page.getByTestId("workers-tab-row")).toHaveCount(ROWS.length);
  await expect(page.getByTestId("workers-tab-state-detail")).toHaveCount(4);

  for (const width of [720, 1440]) {
    await page.setViewportSize({ width, height: 900 });
    for (const scale of [PRODUCT_TEXT_SCALES[0], PRODUCT_TEXT_SCALES.at(-1)!]) {
      await page.evaluate((value) => document.documentElement.style.setProperty("--den-text-scale", String(value)), scale);
      await expect(async () => {
        await expect(page.getByTestId("workers-tab-state-detail")).toHaveCount(4);
        for (const row of await measureRows(page)) {
          const where = `${ROWS.find(({ id }) => id === row.id)!.name} at ${width}px, text ${scale}`;
          let edge = row.left;
          for (const part of row.parts) {
            expect(part.left, `${where}: "${part.text}" starts after the part before it`).toBeGreaterThanOrEqual(edge - 0.5);
            expect(part.top, `${where}: "${part.text}" stays on the row's line`).toBeGreaterThanOrEqual(row.top - 0.5);
            expect(part.bottom, `${where}: "${part.text}" stays on the row's line`).toBeLessThanOrEqual(row.bottom + 0.5);
            edge = part.right;
          }
          expect(edge, `${where}: the last part ends inside the row`).toBeLessThanOrEqual(row.right + 0.5);
          const whole = row.parts.filter(({ text }) => text === "Cancel" || text === "42 turns" || text === "128 tools" || ROWS.some(({ name }) => name === text && name !== LONG_NAME));
          expect(whole.filter((part) => part.clipped), `${where}: names, counts and Cancel are whole`).toEqual([]);
          const readable = row.parts.slice(0, row.parts.findIndex(({ text }) => text === "42 turns"));
          for (const part of readable) {
            expect(part.right - part.left, `${where}: "${part.text}" is readable`).toBeGreaterThan(24);
          }
        }
      }).toPass({ timeout: 10_000 });
    }
  }

  // Keyboard focus shows the whole line that the row had to shorten.
  await page.setViewportSize({ width: 720, height: 900 });
  const asking = page.locator(`[data-testid="workers-tab-row"][data-job-id="${ROWS[0]!.id}"] .den-workers-tab-select`);
  await expect(asking).toHaveAttribute("data-tip", new RegExp(`Asking: ${QUESTION.replace("?", "\\?")}$`));
  await asking.focus();
  await expect(page.getByRole("tooltip")).toContainText(QUESTION);
});
