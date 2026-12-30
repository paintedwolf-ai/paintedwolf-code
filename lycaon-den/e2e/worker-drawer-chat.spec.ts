import { expect, type APIRequestContext, type Locator, type Page } from "@playwright/test";
import type {
  CheckpointListResponse,
  SessionTranscriptPage,
  WorkerHistoryResponse,
  WorkerTask,
} from "../src/api/types.ts";
import type { WorkerSectionKey } from "../src/components/worker/WorkerTranscriptSection.tsx";
import {
  apiJson,
  bootstrapChatSession,
  openBottomTab,
  sendChatPrompt,
  settledChatSessionId,
  webE2e,
} from "./helpers.ts";
import { manualHarnessTools, shellWord } from "./manual-harness-tools.ts";

/** The drawer's sections, top to bottom. */
const SECTION_ORDER: readonly WorkerSectionKey[] = ["summary", "task", "history", "activity", "coordination", "evidence"];

const WORKER = "drawer-notes";

/** One file per round, so each answer's evidence names its own round's file. */
const ROUNDS = [
  { file: "drawer-round-1.md", line: "Round one note" },
  { file: "drawer-round-2.md", line: "Round two note" },
] as const;

type Round = (typeof ROUNDS)[number];

/** What one Activity row is, read from its row component. */
type RowShape = "coordinator" | "group" | "note" | "answer";

async function rowShapes(activity: Locator): Promise<Array<{ key: string; shape: RowShape | undefined; sections: string[] }>> {
  return activity.locator("[data-worker-item-key]").evaluateAll((rows) => rows.map((row) => {
    const key = (row as HTMLElement).dataset.workerItemKey ?? "";
    const group = row.querySelector<HTMLElement>('[data-testid="activity-group-card"]');
    const article = row.querySelector<HTMLElement>('[data-testid="transcript-article-assistant"]');
    let shape: RowShape | undefined;
    if (row.querySelector('[data-testid="transcript-user-attribution"]')) shape = "coordinator";
    else if (group) shape = "group";
    else if (article?.dataset.kind === "agent_note") shape = "note";
    else if (article) shape = "answer";
    return { key, shape, sections: group ? (group.dataset.sections ?? "").split(",").filter(Boolean) : [] };
  }));
}

async function workers(request: APIRequestContext, projectId: string, sessionId: string) {
  return (await apiJson<{ workers: WorkerTask[] }>(
    request, "GET", `/v1/workers?project_id=${projectId}&session_id=${sessionId}`,
  )).workers;
}

/** Writes the round's file, tells the coordinator, reads the file back and closes the round citing it. */
async function runRound(request: APIRequestContext, childSessionId: string, round: Round, note: boolean) {
  const worker = manualHarnessTools(request, childSessionId);
  await worker.completed(await worker.invoke("command", {
    command: `printf '%s\\n' ${shellWord(round.line)} > ${shellWord(round.file)}`,
  }));
  if (note) {
    await worker.completed(await worker.invoke("message_coordinator", { text: `Wrote ${round.file}; checking it next.` }));
  }
  await worker.completed(await worker.invoke("command", { command: `cat ${shellWord(round.file)}` }));
  await worker.completed(await worker.invoke("complete_leg", {
    leg_status: "complete",
    brief: `Wrote ${round.file}.`,
    findings: [{ path: round.file, line: 1, excerpt: round.line }],
    verification: { method: "inspection", reason: `Read ${round.file} back.` },
  }));
}

/** Waits until the worker's round `ordinal` has settled complete. */
async function roundSettled(request: APIRequestContext, projectId: string, sessionId: string, ordinal: number) {
  let settled: WorkerTask | undefined;
  await expect.poll(async () => {
    settled = (await workers(request, projectId, sessionId))
      .find((worker) => worker.worker_name === WORKER && worker.round === ordinal);
    return settled?.status;
  }, { timeout: 60_000 }).toBe("complete");
  return settled!;
}

const normalized = (text: string | null | undefined) => (text ?? "").replace(/\s+/g, " ").trim();

async function openDrawer(page: Page, projectId: string, sessionId: string, job: WorkerTask) {
  const workerId = job.worker_record_id!;
  await expect(page.getByTestId("focused-project-nav")).toHaveAttribute("data-project-id", projectId);
  expect(await settledChatSessionId(page)).toBe(sessionId);
  await openBottomTab(page, "workers");
  const row = page.getByTestId("workers-tab-row");
  await expect(row).toHaveCount(1);
  await expect(row).toHaveAttribute("data-job-id", job.id);
  // A refresh can supersede a request after headers but before its body arrives.
  const delivery = page.waitForEvent("requestfinished", (request) => {
    const url = new URL(request.url());
    return url.pathname === "/v1/workers/history" && url.searchParams.get("project_id") === projectId
      && url.searchParams.get("session_id") === sessionId && url.searchParams.get("worker") === workerId;
  });
  await row.locator("button.den-workers-tab-select").click();
  const response = await (await delivery).response();
  if (!response) throw new Error("Worker history finished without a response.");
  expect(response.ok()).toBe(true);
  const history = await response.json() as WorkerHistoryResponse;
  expect(history.worker_id).toBe(workerId);
  expect(history.name).toBe(WORKER);
  return history;
}

webE2e("worker drawer draws two rounds with the chat's rows", async ({ page, request }) => {
  webE2e.setTimeout(240_000);
  const project = await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  let finalJob: WorkerTask;
  try {
    await sendChatPrompt(page, "Start a worker that writes one note per round.");
    const coordinator = manualHarnessTools(request, sessionId);
    // A dispatch needs a deliverable row first.
    await coordinator.completed(await coordinator.invoke("update_progress", { replace: [{ label: "Write one note per round" }] }));
    await coordinator.completed(await coordinator.invoke("task", {
      agent_type: "implementer",
      name: WORKER,
      scope: { mode: "write" },
      brief: { goal: `Write ${ROUNDS[0].file}.`, done_when: [`${ROUNDS[0].file} holds one line.`] },
    }));
    let worker: WorkerTask | undefined;
    await expect.poll(async () => {
      worker = (await workers(request, project.id, sessionId)).find((row) => row.worker_name === WORKER);
      return worker?.child_session_id;
    }).toBeTruthy();
    const childSessionId = worker!.child_session_id!;
    await runRound(request, childSessionId, ROUNDS[0], true);
    await roundSettled(request, project.id, sessionId, 1);

    // The coordinator's turn was held at its next call; it starts round 2 there.
    await coordinator.completed(await coordinator.invoke("instruct_worker", {
      worker: WORKER, instructions: `Write ${ROUNDS[1].file}.`,
    }));
    await runRound(request, childSessionId, ROUNDS[1], false);
    finalJob = await roundSettled(request, project.id, sessionId, 2);
    expect(worker!.worker_record_id).toBeTruthy();
    expect(finalJob.worker_record_id).toBe(worker!.worker_record_id);
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Harness reply." });
  }
  const history = await openDrawer(page, project.id, sessionId, finalJob);
  const rounds = [...history.rounds].sort((a, b) => a.ordinal - b.ordinal);
  expect(rounds).toHaveLength(ROUNDS.length);

  const drawer = page.getByTestId("worker-transcript");
  await expect(drawer.getByTestId("worker-history-round")).toHaveCount(ROUNDS.length, { timeout: 30_000 });

  // Sections keep their order.
  const sections = await drawer.locator(".den-worker-transcript-pane > .den-worker-transcript-section")
    .evaluateAll((nodes) => nodes.map((node) => (node as HTMLElement).dataset.section ?? ""));
  expect(sections).toEqual(SECTION_ORDER.filter((key) => sections.includes(key)));
  expect(sections).toEqual(expect.arrayContaining(SECTION_ORDER.filter((key) => key !== "summary")));

  // Activity: each round opens with the coordinator's row and ends with its answer;
  // the note splits round 1's work into two groups, and each write is in Files edited.
  const activity = drawer.getByTestId("worker-activity");
  const expected: Array<{ shape: RowShape; files: boolean }> = [
    { shape: "coordinator", files: false },
    { shape: "group", files: true },
    { shape: "note", files: false },
    { shape: "group", files: false },
    { shape: "answer", files: false },
    { shape: "coordinator", files: false },
    { shape: "group", files: true },
    { shape: "answer", files: false },
  ];
  await expect.poll(async () => (await rowShapes(activity)).map((row) => row.shape), { timeout: 30_000 })
    .toEqual(expected.map((row) => row.shape));
  const rows = await rowShapes(activity);
  rows.forEach((row, index) => {
    if (row.shape !== "group") return;
    expect(row.sections, `group ${index}`).toContain("activities");
    expect(row.sections.includes("files"), `group ${index}`).toBe(expected[index]!.files);
  });

  // Each round's Coordinator row shows what that round was given.
  const coordinatorRows = activity.locator("[data-worker-item-key]").filter({ has: page.getByTestId("transcript-user-attribution") });
  await expect(coordinatorRows).toHaveCount(ROUNDS.length);
  await expect.poll(async () => normalized(await coordinatorRows.nth(0).locator(".bubble--user").textContent()))
    .toBe(normalized(rounds[0]!.brief));
  const instruction = history.messages.filter((message) =>
    message.seq >= (rounds[1]!.instruction_first_seq ?? 0) && message.seq <= (rounds[1]!.instruction_last_seq ?? rounds[1]!.instruction_first_seq ?? 0));
  expect(instruction.length).toBeGreaterThan(0);
  await expect.poll(async () => normalized(await coordinatorRows.nth(1).locator(".bubble--user").textContent()))
    .toBe(normalized(instruction.map((message) => message.body).join(" ")));

  // Each answer carries its own round's evidence.
  const answerKeys = rows.filter((row) => row.shape === "answer").map((row) => row.key);
  for (const [index, key] of answerKeys.entries()) {
    const evidence = activity.locator(`[data-worker-item-key="${key}"]`).getByTestId("citation-evidence-chicklet");
    await expect(evidence).toHaveCount(1);
    await evidence.locator("button").first().click();
    const panel = evidence.getByTestId("citation-evidence-chicklet-panel");
    await expect(panel).toBeVisible();
    const paths = await panel.locator("[data-path]").evaluateAll((nodes) =>
      [...new Set(nodes.map((node) => (node as HTMLElement).dataset.path ?? ""))]);
    expect(paths, `answer ${index + 1}`).toEqual([ROUNDS[index]!.file]);
  }
});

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
