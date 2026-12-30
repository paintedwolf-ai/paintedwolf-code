import { expect, type APIRequestContext, type Locator, type Page } from "@playwright/test";
import type { WorkerHistoryResponse, WorkerTask } from "../src/api/types.ts";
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
