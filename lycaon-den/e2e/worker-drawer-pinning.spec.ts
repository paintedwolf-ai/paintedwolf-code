import { expect, type Page } from "@playwright/test";
import type { SessionTranscriptPage, WorkerHistoryResponse, WorkerTask } from "../src/api/types.ts";
import { PRODUCT_TEXT_SCALES } from "../shared/app-state-types.ts";
import { MAX_TEXT_SCALE } from "../src/platform/desktop/accessibility-text-size.ts";
import { bootstrapChatSession, openBottomTab, webE2e } from "./helpers.ts";

const RECORD_ID = "3f1c6a2e-9b4d-4e7a-8c15-2d6f0b9a7e31";
const JOB_IDS = ["3f1c6a2e-9b4d-4e7a-8c15-2d6f0b9a7e32", "3f1c6a2e-9b4d-4e7a-8c15-2d6f0b9a7e33"] as const;
const CHILD_SESSION_ID = "3f1c6a2e-9b4d-4e7a-8c15-2d6f0b9a7e34";

/** Every reading size the settings offer, alone and composed with the largest system text size. */
const TEXT_SCALES = PRODUCT_TEXT_SCALES.flatMap((scale) => [scale, scale * MAX_TEXT_SCALE]);

/** One page of activity, so the drawer's geometry holds still while it is measured. */
const rows: SessionTranscriptPage["messages"] = Array.from({ length: 40 }, (_, index) => ({
  id: `pinning-row-${index + 1}`,
  worker_id: JOB_IDS[index < 20 ? 0 : 1],
  ord: index + 1,
  seq: index + 1,
  role: "assistant",
  origin: "model",
  authority: "none",
  trust_tier: "trusted",
  status: "complete",
  content: `Step ${index + 1}.`,
  created_at: "2026-12-01T12:00:00Z",
}));

async function installDrawerRoutes(page: Page): Promise<{ useProject: (id: string) => void }> {
  let sessionId = "";
  let projectId = "";
  const worker = (): WorkerTask => ({
    id: JOB_IDS[1],
    worker_record_id: RECORD_ID,
    worker_name: "audit",
    label: "audit",
    round: 2,
    project_id: projectId,
    parent_session_id: sessionId,
    child_session_id: CHILD_SESSION_ID,
    agent_type: "implementer",
    status: "complete",
    brief: "Audit the request handler",
    created_at: "2026-12-01T11:00:00Z",
  });
  const history = (): WorkerHistoryResponse => ({
    worker_id: RECORD_ID,
    name: "audit",
    agent_type: "implementer",
    state: "idle",
    brief: "Goal:\nAudit the request handler\n\nDone when:\n- The bounds check holds",
    messages: [],
    rounds: JOB_IDS.map((jobId, index) => ({
      ordinal: index + 1,
      worker_id: jobId,
      status: "complete",
      result: { summary: `Round ${index + 1} fixed the bounds check.`, change_report: { changed_paths: [`src/handler-${index + 1}.ts`] } },
      created_at: `2026-12-01T11:0${index}:00Z`,
      settled_at: `2026-12-01T11:0${index}:30Z`,
    })),
  });
  await page.route("**/v1/sessions/*/bootstrap", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { session?: { id?: string; project_id?: string }; workers?: WorkerTask[] };
    if (body.session?.id) sessionId = body.session.id;
    if (body.session?.project_id) projectId = body.session.project_id;
    await route.fulfill({ response, json: { ...body, workers: [worker()] } });
  });
  await page.route("**/v1/workers**", async (route) => {
    if (route.request().method() !== "GET") return route.continue();
    await route.fulfill({ json: { workers: [worker()] } });
  });
  // Registered last, so it answers before the roster route above.
  await page.route("**/v1/workers/history**", (route) => route.fulfill({ json: history() }));
  await page.route(`**/v1/sessions/${CHILD_SESSION_ID}/messages**`, (route) =>
    route.fulfill({ json: { messages: rows, watermark: rows.length, turn_clocks: {}, turn_loads: {} } satisfies SessionTranscriptPage }));
  return { useProject: (id) => { projectId ||= id; } };
}

const drawerViewport = (page: Page) => page.getByTestId("worker-transcript");

webE2e.describe("worker drawer pinned titles", () => {
  webE2e("keeps each title's text in its box and lands each section below the titles at every text size", async ({ page }) => {
    webE2e.setTimeout(180_000);
    const routes = await installDrawerRoutes(page);
    const project = await bootstrapChatSession(page);
    routes.useProject(project.id);
    await openBottomTab(page, "workers");
    await page.getByTestId("workers-tab-row").first().getByRole("button").first().click();
    await expect(page.getByTestId("worker-history-round")).toHaveCount(JOB_IDS.length, { timeout: 30_000 });
    await expect(page.getByTestId("worker-activity").locator("[data-worker-item-key]").first()).toBeVisible({ timeout: 30_000 });
    const sectionKeys = await drawerViewport(page).evaluate((viewport) =>
      [...viewport.querySelectorAll<HTMLElement>(".den-worker-transcript-pane > .den-worker-transcript-section")]
        .map((section) => section.dataset.section ?? ""));
    expect(sectionKeys).toEqual(expect.arrayContaining(["task", "history", "activity", "coordination"]));

    for (const scale of TEXT_SCALES) {
      await page.evaluate((value) => document.documentElement.style.setProperty("--den-text-scale", String(value)), scale);
      for (const at of [0, 0.25, 0.5, 0.75, 1]) {
        // A section glide still landing from the previous scale moves the titles, so read once it settles.
        await expect(async () => {
          const titles = await drawerViewport(page).evaluate((viewport, fraction) => {
            viewport.scrollTop = fraction * (viewport.scrollHeight - viewport.clientHeight);
            return [...viewport.querySelectorAll<HTMLElement>(".den-worker-transcript-section-summary")].map((summary) => {
              const box = summary.getBoundingClientRect();
              const text = summary.querySelector("h3")!.getBoundingClientRect();
              return { top: box.top, bottom: box.bottom, textTop: text.top, textBottom: text.bottom };
            });
          }, at);
          titles.forEach((title, index) => {
            const where = `scale ${scale}, at ${at}, title ${index}`;
            expect(title.textTop, where).toBeGreaterThanOrEqual(title.top - 0.5);
            expect(title.textBottom, where).toBeLessThanOrEqual(title.bottom + 0.5);
            // Titles stack edge to edge, sharing a one-pixel rule, and never cover one another.
            const above = titles[index - 1];
            if (above) expect(title.top, where).toBeGreaterThanOrEqual(above.bottom - 1.5);
          });
        }).toPass({ timeout: 10_000 });
      }
      for (const key of sectionKeys) {
        await drawerViewport(page).locator(`[data-section="${key}"] > .den-worker-transcript-section-summary`).click();
        await expect(async () => {
          const landed = await drawerViewport(page).evaluate((viewport, sectionKey) => {
            const section = viewport.querySelector<HTMLElement>(`[data-section="${sectionKey}"]`)!;
            const title = section.querySelector<HTMLElement>(":scope > .den-worker-transcript-section-summary")!.getBoundingClientRect();
            const body = section.querySelector<HTMLElement>(":scope > .den-worker-transcript-section-body")!.getBoundingClientRect();
            return { titleBottom: title.bottom, bodyTop: body.top };
          }, key);
          // The body's first line starts at the foot of the pinned stack, not under it.
          expect(landed.bodyTop - landed.titleBottom, `scale ${scale}, ${key}`).toBeGreaterThanOrEqual(-1.5);
          expect(landed.bodyTop - landed.titleBottom, `scale ${scale}, ${key}`).toBeLessThanOrEqual(2);
        }).toPass({ timeout: 10_000 });
      }
    }
  });
});
