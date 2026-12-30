import { expect, type Page } from "@playwright/test";
import type {
  CheckpointListResponse,
  SessionTranscriptPage,
  WorkerHistoryResponse,
  WorkerTask,
} from "../src/api/types.ts";
import { bootstrapChatSession, webE2e } from "./helpers.ts";

const RECORD_ID = "4a2d7b3f-8c5e-4f8b-9d26-3e7a1c0b8f41";
const WORKER_ID = "4a2d7b3f-8c5e-4f8b-9d26-3e7a1c0b8f42";
const CHILD_SESSION_ID = "4a2d7b3f-8c5e-4f8b-9d26-3e7a1c0b8f43";
const CHECKPOINT_ID = "4a2d7b3f-8c5e-4f8b-9d26-3e7a1c0b8f44";
const TARGET_CALL_ID = "worker-far-step-call";
const EARLY_CALL_ID = "worker-early-step-call";
const TOTAL_ROWS = 80;
const EARLY_ROW_INDEX = 4;
const TARGET_ROW_INDEX = 74;

/** Eighty rows exceed VirtualCardList's 60-row threshold so row 75 starts outside the drawn window. */
const rows: SessionTranscriptPage["messages"] = Array.from(
  { length: TOTAL_ROWS },
  (_, index) => {
    if (index === EARLY_ROW_INDEX) {
      return {
        id: `worker-row-${index + 1}`,
        worker_id: WORKER_ID,
        ord: index + 1,
        seq: index + 1,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        status: "complete",
        content: "Early worker step output for disclosure scroll test.",
        created_at: "2026-12-01T12:00:00Z",
        tool_result: {
          content: "Early worker step output for disclosure scroll test.",
          tool: "command",
          tool_call_id: EARLY_CALL_ID,
          assistant_message_id: `worker-row-${index}`,
        },
      };
    }
    if (index === TARGET_ROW_INDEX) {
      return {
        id: `worker-row-${index + 1}`,
        worker_id: WORKER_ID,
        ord: index + 1,
        seq: index + 1,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        status: "complete",
        content: "Far worker step output.",
        created_at: "2026-12-01T12:00:00Z",
        tool_result: {
          content: "Far worker step output.",
          tool: "command",
          tool_call_id: TARGET_CALL_ID,
          assistant_message_id: `worker-row-${index}`,
        },
      };
    }
    return {
      id: `worker-row-${index + 1}`,
      worker_id: WORKER_ID,
      ord: index + 1,
      seq: index + 1,
      role: "assistant",
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      status: "complete",
      content: `Worker step ${index + 1}: verifying long transcript virtualization behavior.`,
      created_at: "2026-12-01T12:00:00Z",
    };
  },
);

async function installShowInChatRoutes(page: Page): Promise<void> {
  let sessionId = "";
  let projectId = "";

  const worker = (): WorkerTask => ({
    id: WORKER_ID,
    worker_record_id: RECORD_ID,
    worker_name: "audit",
    label: "audit",
    round: 1,
    project_id: projectId,
    parent_session_id: sessionId,
    child_session_id: CHILD_SESSION_ID,
    agent_type: "implementer",
    status: "running",
    brief: "Audit the worker transcript reveal flow",
    created_at: "2026-12-01T11:00:00Z",
  });

  const history = (): WorkerHistoryResponse => ({
    worker_id: RECORD_ID,
    name: "audit",
    agent_type: "implementer",
    state: "working",
    brief: "Audit the worker transcript reveal flow",
    messages: [],
    rounds: [
      {
        ordinal: 1,
        worker_id: WORKER_ID,
        status: "running",
        created_at: "2026-12-01T11:00:00Z",
      },
    ],
  });

  const checkpoint = (): CheckpointListResponse["checkpoints"][number] => ({
    id: CHECKPOINT_ID,
    session_id: CHILD_SESSION_ID,
    kind: "tool_approval",
    status: "pending",
    issued_at: "2026-12-01T12:01:00Z",
    tool_approval: {
      tool_call_id: TARGET_CALL_ID,
      plan: {
        id: "plan-worker-show-in-chat",
        action_digest: "digest-worker-show-in-chat",
        stage: "pre_send",
        subject: {
          kind: "secret",
          title: "Credential detected before sending this model request",
          targets: [
            {
              kind: "secret",
              label: "API Token",
            },
          ],
        },
        presentation: {
          action: "Send model request",
          tool: "model_request",
          gate: "secret_outbound",
          impact: "This action would expose a credential outside protected secret storage.",
          cited: [
            {
              gate: "secret_outbound",
              key: "action.tool",
              value: "model_request",
              source: "test_fixture",
            },
          ],
          location: {
            origin: ".env.local:7",
            destination: "Model",
            origin_kind: "file",
            destination_kind: "service",
            path: ".env.local",
            line: 7,
            reveal_tool_call_id: TARGET_CALL_ID,
          },
        },
        reasons: ["secret_outbound"],
        recommended_option_id: "track_and_replace",
        options: [
          {
            id: "track_and_replace",
            kind: "tracked",
            rung: "tracked",
            title: "Protect",
            decision_action: "approve",
            coverage: "This request only",
            expires_when: "After this request",
            reask_when: "On the next secret",
          },
        ],
      },
    },
  });

  await page.route("**/v1/sessions/*/bootstrap", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as {
      session?: { id?: string; project_id?: string };
      workers?: WorkerTask[];
      checkpoints?: CheckpointListResponse["checkpoints"];
    };
    if (body.session?.id) sessionId = body.session.id;
    if (body.session?.project_id) projectId = body.session.project_id;
    await route.fulfill({
      response,
      json: {
        ...body,
        workers: [worker()],
        checkpoints: [checkpoint()],
      },
    });
  });
  await page.route("**/v1/sessions/*/checkpoints**", (route) =>
    route.fulfill({ json: { checkpoints: [checkpoint()] } }),
  );
  await page.route("**/v1/workers**", async (route) => {
    if (route.request().method() !== "GET") return route.continue();
    await route.fulfill({ json: { workers: [worker()] } });
  });
  await page.route("**/v1/workers/history**", (route) =>
    route.fulfill({ json: history() }),
  );
  await page.route(`**/v1/sessions/${CHILD_SESSION_ID}/messages**`, (route) =>
    route.fulfill({
      json: {
        messages: rows,
        watermark: rows.length,
        turn_clocks: {},
        turn_loads: {},
      } satisfies SessionTranscriptPage,
    }),
  );
}

webE2e.describe("worker drawer Show in chat", () => {
  webE2e(
    "opens the drawer and scrolls a virtualized worker step into the visible drawer area",
    async ({ page }) => {
      webE2e.setTimeout(180_000);
      await installShowInChatRoutes(page);
      await bootstrapChatSession(page);

      const showInChat = page.getByTestId("approval-show-in-chat");
      await expect(showInChat).toBeVisible({ timeout: 30_000 });
      await expect(page.getByTestId("worker-transcript")).toHaveCount(0);

      await showInChat.click();

      const drawer = page.getByTestId("worker-transcript");
      await expect(drawer).toBeVisible({ timeout: 30_000 });

      const targetStep = drawer.locator(`[data-tool-call-id="${TARGET_CALL_ID}"]`);
      await expect(targetStep).toBeVisible({ timeout: 15_000 });

      await expect(async () => {
        const geometry = await drawer.evaluate((viewport, callId) => {
          const step = viewport.querySelector<HTMLElement>(
            `[data-tool-call-id="${callId}"]`,
          );
          if (!step) return null;
          const vBox = viewport.getBoundingClientRect();
          const sBox = step.getBoundingClientRect();
          return {
            scrollTop: viewport.scrollTop,
            vTop: vBox.top,
            vBottom: vBox.bottom,
            sTop: sBox.top,
            sBottom: sBox.bottom,
            height: sBox.height,
          };
        }, TARGET_CALL_ID);
        expect(geometry).not.toBeNull();
        expect(geometry!.height).toBeGreaterThan(0);
        expect(geometry!.scrollTop).toBeGreaterThan(0);
        expect(geometry!.sTop).toBeGreaterThanOrEqual(geometry!.vTop - 2);
        expect(geometry!.sBottom).toBeLessThanOrEqual(geometry!.vBottom + 2);
      }).toPass({ timeout: 15_000 });
    },
  );

  webE2e(
    "keeps scrollTop at 0 on open and stays in the middle when toggling a disclosure",
    async ({ page }) => {
      webE2e.setTimeout(180_000);
      await installShowInChatRoutes(page);
      await bootstrapChatSession(page);

      const workersTab = page.getByTestId("tab-workers");
      await expect(workersTab).toBeVisible({ timeout: 30_000 });
      await workersTab.click();

      const workerRowButton = page
        .locator('[data-testid="workers-tab-row"] button.den-workers-tab-select')
        .first();
      await expect(workerRowButton).toBeVisible({ timeout: 15_000 });
      await workerRowButton.click();

      const drawer = page.getByTestId("worker-transcript");
      await expect(drawer).toBeVisible({ timeout: 30_000 });

      // Wait until real overflowing transcript layout has rendered.
      await expect(async () => {
        const metrics = await drawer.evaluate((el) => ({
          clientHeight: el.clientHeight,
          scrollHeight: el.scrollHeight,
        }));
        expect(metrics.clientHeight).toBeGreaterThan(100);
        expect(metrics.scrollHeight).toBeGreaterThan(metrics.clientHeight + 400);
      }).toPass({ timeout: 15_000 });

      // Allow any tail-pinning ResizeObserver / animation-frame layout pass to settle.
      await drawer.evaluate(
        () =>
          new Promise<void>((resolve) =>
            requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
          ),
      );
      const openScroll = await drawer.evaluate((el) => ({
        scrollTop: el.scrollTop,
        maxScroll: el.scrollHeight - el.clientHeight,
      }));
      expect(openScroll.scrollTop).toBe(0);

      // Scroll reader into the middle of the drawer and toggle a real disclosure button open and closed.
      const midTarget = Math.min(320, Math.floor(openScroll.maxScroll / 2));
      await drawer.evaluate((el, y) => {
        el.scrollTop = y;
      }, midTarget);
      await drawer.evaluate(
        () =>
          new Promise<void>((resolve) =>
            requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
          ),
      );

      const toggleBtn = drawer
        .locator(".den-activity-span button.den-transcript-disclosure-toggle")
        .first();
      await expect(toggleBtn).toBeVisible({ timeout: 15_000 });
      await expect(toggleBtn).toHaveAttribute("aria-expanded", "false");

      await toggleBtn.click();
      await expect(toggleBtn).toHaveAttribute("aria-expanded", "true");
      await drawer.evaluate(
        () =>
          new Promise<void>((resolve) =>
            requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
          ),
      );
      const afterOpen = await drawer.evaluate((el) => ({
        scrollTop: el.scrollTop,
        maxScroll: el.scrollHeight - el.clientHeight,
      }));
      expect(afterOpen.scrollTop).toBeLessThan(afterOpen.maxScroll - 100);

      await toggleBtn.click();
      await expect(toggleBtn).toHaveAttribute("aria-expanded", "false");
      await drawer.evaluate(
        () =>
          new Promise<void>((resolve) =>
            requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
          ),
      );
      const afterClose = await drawer.evaluate((el) => ({
        scrollTop: el.scrollTop,
        maxScroll: el.scrollHeight - el.clientHeight,
      }));
      expect(afterClose.scrollTop).toBeLessThan(afterClose.maxScroll - 100);
    },
  );
});
