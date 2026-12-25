import { writeFileSync } from "node:fs";
import path from "node:path";
import { expect, type APIRequestContext, type Page } from "@playwright/test";
import type { Project, SessionTranscriptPage } from "../../src/api/types.ts";
import {
  activateProject,
  apiConfig,
  apiJson,
  apiPostPrompt,
  bootstrapActiveProject,
  e2eTempDir,
  e2eUniqueLabel,
  expectShellReady,
  gotoShell,
  liveChatStage,
  seedAppState,
  settledChatSessionId,
  trackCreatedProject,
  waitForChatComposerReady,
  webE2e,
} from "../helpers.ts";
import { manualHarnessTools } from "../manual-harness-tools.ts";
import { settleOutsideCommand } from "./settle-outside-command.ts";

async function respondManualReply(request: APIRequestContext, sessionId: string, content: string): Promise<void> {
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  const response = await request.get(`${apiUrl}/harness/llm/pending?wait=30000&session_id=${sessionId}`, { headers });
  expect(response.ok(), await response.text()).toBeTruthy();
  const pending = (await response.json()) as { pending: boolean; id: string; session_id: string };
  expect(pending.pending).toBe(true);
  expect(pending.session_id).toBe(sessionId);
  const reply = await request.post(`${apiUrl}/harness/llm/respond`, {
    headers,
    data: { id: pending.id, content },
  });
  expect(reply.ok(), await reply.text()).toBeTruthy();
}

async function createDraftProject(request: APIRequestContext, name: string): Promise<Project> {
  const { apiUrl, token } = apiConfig();
  const res = await request.post(`${apiUrl}/v1/projects`, {
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    data: { name, roots: [], draft: true },
  });
  expect(res.ok(), await res.text()).toBeTruthy();
  const project = (await res.json()) as Project;
  trackCreatedProject(request, project.id);
  return project;
}

function trackSourceResponses(page: Page) {
  const records: Array<{ method: string; pathname: string; status: number }> = [];
  page.on("response", (response) => {
    const pathname = new URL(response.url()).pathname;
    if (
      pathname.includes("/source/symbols") ||
      pathname.includes("/source/format-settings") ||
      pathname.includes("/source/attribution") ||
      pathname.endsWith("/navigation")
    ) {
      records.push({ method: response.request().method(), pathname, status: response.status() });
    }
  });
  return records;
}

async function returnToChat(page: Page, sessionId: string) {
  await page.locator(`[data-testid="focused-session-list"] [data-session-id="${sessionId}"]`).click();
  await expect(liveChatStage(page).getByTestId("chat-stream")).toBeVisible({ timeout: 15_000 });
}

webE2e("draft project outside links open cleanly, dedupe tabs, reveal folders, and persist across reload", async ({ page, request }, testInfo) => {
  const project = await createDraftProject(request, e2eUniqueLabel("Outside links draft"));
  await seedAppState(page, { lastActiveProjectId: project.id });
  await gotoShell(page);
  await activateProject(page, project.id);
  await waitForChatComposerReady(page);
  const sessionId = await settledChatSessionId(page);

  const sourceResponses = trackSourceResponses(page);
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  let prometheusAbsPath = "";
  try {
    const sent = await apiPostPrompt(request, sessionId, {
      text: "Create docker-compose.yml, prometheus/prometheus.yml, and dashboard.json in scratch.",
    });
    expect(sent.ok(), await sent.text()).toBe(true);
    const driver = manualHarnessTools(request, sessionId);
    await driver.loadTools("command");

    const writeCall = await driver.invoke("command", {
      command: [
        "mkdir -p \"$scratch\"/prometheus",
        "printf 'services:\\n  prometheus:\\n    image: prom/prometheus:latest\\n' > \"$scratch\"/docker-compose.yml",
        "printf 'global:\\n  scrape_interval: 15s\\n' > \"$scratch\"/prometheus/prometheus.yml",
        "printf '{\"title\": \"Metrics Dashboard\", \"panels\": []}\\n' > \"$scratch\"/dashboard.json",
      ].join(" && "),
    });
    await settleOutsideCommand(request, sessionId, writeCall);

    const transcript = await apiJson<SessionTranscriptPage>(request, "GET", `/v1/sessions/${sessionId}/messages`);
    const locations = transcript.messages.find((m) => m.tool_result?.tool_call_id === writeCall)?.source_context?.locations ?? [];
    const composeLoc = locations.find((entry) => entry.path.endsWith("/docker-compose.yml"));
    const promLoc = locations.find((entry) => entry.path.endsWith("/prometheus/prometheus.yml"));
    const dashLoc = locations.find((entry) => entry.path.endsWith("/dashboard.json"));
    expect(composeLoc?.file_id).toBeTruthy();
    expect(promLoc?.file_id).toBeTruthy();
    expect(dashLoc?.file_id).toBeTruthy();
    const composeAbsPath = `/${composeLoc!.path}`;
    prometheusAbsPath = `/${promLoc!.path}`;
    const dashAbsPath = `/${dashLoc!.path}`;

    const closingReply = [
      "Created the monitoring stack:",
      "- Compose file: `docker-compose.yml`",
      `- Prometheus config: \`${prometheusAbsPath}\``,
      "- Grafana dashboard: `$scratch/dashboard.json`",
      "- Config folder: `$scratch/prometheus`",
    ].join("\n");
    await respondManualReply(request, sessionId, closingReply);

    const prose = liveChatStage(page).locator(".assistant-prose").last();
    const composeBtn = prose.getByRole("button", { name: "docker-compose.yml", exact: true });
    const promBtn = prose.getByRole("button", { name: prometheusAbsPath, exact: true });
    const dashBtn = prose.getByRole("button", { name: "$scratch/dashboard.json", exact: true });
    const promDirBtn = prose.getByRole("button", { name: "$scratch/prometheus", exact: true });
    await expect(composeBtn).toBeVisible({ timeout: 15_000 });
    await expect(promBtn).toBeVisible();
    await expect(dashBtn).toBeVisible();
    await expect(promDirBtn).toBeVisible();
    // Before Files mounts chat locations, outside links show exact host paths.
    await expect(composeBtn).toHaveAttribute("data-tip", composeAbsPath);
    await expect(promBtn).toHaveAttribute("data-tip", prometheusAbsPath);
    await expect(promBtn).toHaveAttribute("data-tip-when-clipped", "");
    await expect(dashBtn).toHaveAttribute("data-tip", dashAbsPath);

    const followUp = await apiPostPrompt(request, sessionId, { text: "Remind me where the dashboard is." });
    expect(followUp.ok(), await followUp.text()).toBe(true);
    await respondManualReply(request, sessionId, "Dashboard path: `@scratch/dashboard.json`.");
    const atScratchProse = liveChatStage(page).locator(".assistant-prose").last();
    const atScratchBtn = atScratchProse.getByRole("button", { name: "@scratch/dashboard.json", exact: true });
    await expect(atScratchBtn).toBeVisible({ timeout: 15_000 });
    await expect(atScratchBtn).toHaveAttribute("data-tip", dashAbsPath);
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Harness reply." });
  }

  const stream = liveChatStage(page);
  const editorContent = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  const tree = page.getByTestId("files-tree");

  await stream.getByRole("button", { name: "docker-compose.yml", exact: true }).click();
  await expect(editorContent).toContainText("prom/prometheus:latest", { timeout: 15_000 });
  await expect(tree.getByTestId("files-tree-dir").filter({ hasText: "@scratch" })).toBeVisible();
  await expect(tree.locator('.den-files-tree__label--file[aria-current="true"]').filter({ hasText: "docker-compose.yml" })).toBeVisible({ timeout: 15_000 });
  await page.screenshot({ path: testInfo.outputPath("draft-docker-compose-open.png") });

  await returnToChat(page, sessionId);
  await stream.getByRole("button", { name: prometheusAbsPath, exact: true }).click();
  await expect(editorContent).toContainText("scrape_interval: 15s", { timeout: 15_000 });
  await expect(tree.locator('.den-files-tree__label--file[aria-current="true"]').filter({ hasText: "prometheus.yml" })).toBeVisible({ timeout: 15_000 });

  await returnToChat(page, sessionId);
  // After Files loads chat locations, tooltips use location labels.
  await expect(stream.getByRole("button", { name: "docker-compose.yml", exact: true })).toHaveAttribute("data-tip", "@scratch/docker-compose.yml", { timeout: 15_000 });
  await expect(stream.getByRole("button", { name: "$scratch/dashboard.json", exact: true })).toHaveAttribute("data-tip", "@scratch/dashboard.json");
  await expect(stream.getByRole("button", { name: "$scratch/prometheus", exact: true })).toHaveAttribute("data-tip", "@scratch/prometheus");
  await stream.getByRole("button", { name: "$scratch/dashboard.json", exact: true }).click();
  await expect(editorContent).toContainText("Metrics Dashboard", { timeout: 15_000 });
  await expect(tree.locator('.den-files-tree__label--file[aria-current="true"]').filter({ hasText: "dashboard.json" })).toBeVisible({ timeout: 15_000 });

  await returnToChat(page, sessionId);
  await stream.getByRole("button", { name: "$scratch/dashboard.json", exact: true }).click();
  await expect(editorContent).toContainText("Metrics Dashboard", { timeout: 15_000 });
  await tree.getByTestId("files-tree-file").filter({ hasText: "dashboard.json" }).first().dblclick();
  await expect(editorContent).toContainText("Metrics Dashboard", { timeout: 15_000 });
  await expect(page.getByTestId("files-tab").filter({ hasText: "dashboard" })).toHaveCount(1);
  await expect(page.getByTestId("files-tab")).toHaveCount(3);

  await returnToChat(page, sessionId);
  await stream.getByRole("button", { name: "@scratch/dashboard.json", exact: true }).click();
  await expect(editorContent).toContainText("Metrics Dashboard", { timeout: 15_000 });
  await expect(page.getByTestId("files-tab").filter({ hasText: "dashboard" })).toHaveCount(1);
  await expect(page.getByTestId("files-tab")).toHaveCount(3);

  await returnToChat(page, sessionId);
  await stream.getByRole("button", { name: "$scratch/prometheus", exact: true }).click();
  await expect(tree.locator('.den-files-tree__label--dir[aria-current="true"]').filter({ hasText: "prometheus" })).toBeVisible({ timeout: 15_000 });
  await expect(page.getByTestId("files-tab")).toHaveCount(3);
  await page.screenshot({ path: testInfo.outputPath("draft-folder-reveal.png") });

  const clientErrors = sourceResponses.filter((r) => r.status >= 400 && r.status < 500);
  expect(clientErrors, JSON.stringify(sourceResponses)).toEqual([]);

  await page.reload();
  await expectShellReady(page);
  await activateProject(page, project.id);
  await returnToChat(page, sessionId);
  const reloadedLink = liveChatStage(page).getByRole("button", { name: "docker-compose.yml", exact: true });
  await expect(reloadedLink).toBeVisible({ timeout: 15_000 });
  await reloadedLink.click();
  await expect(editorContent).toContainText("prom/prometheus:latest", { timeout: 15_000 });
  await page.screenshot({ path: testInfo.outputPath("draft-reloaded-open.png") });

  const afterReloadErrors = sourceResponses.filter((r) => r.status >= 400 && r.status < 500);
  expect(afterReloadErrors, JSON.stringify(sourceResponses)).toEqual([]);
});

webE2e("attached-repo project: in-root and $scratch links both open cleanly without 4xx", async ({ page, request }, testInfo) => {
  const root = e2eTempDir(request, "outside-links-attached");
  writeFileSync(path.join(root, "service.yaml"), "name: attached-service\nversion: 1\n");
  await bootstrapActiveProject(page, request, root, e2eUniqueLabel("Outside links attached"));
  await waitForChatComposerReady(page);
  const sessionId = await settledChatSessionId(page);

  const sourceResponses = trackSourceResponses(page);
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    const sent = await apiPostPrompt(request, sessionId, {
      text: "Inspect service.yaml and write a scratch summary in $scratch/summary.yaml.",
    });
    expect(sent.ok(), await sent.text()).toBe(true);
    const driver = manualHarnessTools(request, sessionId);
    await driver.loadTools("command");

    const call = await driver.invoke("command", {
      command: "cat service.yaml && printf 'summary: ok\\nowner: scratch\\n' > \"$scratch\"/summary.yaml",
    });
    await settleOutsideCommand(request, sessionId, call);
    await respondManualReply(request, sessionId, "Reviewed `service.yaml` and saved notes to `$scratch/summary.yaml`.");

    const prose = liveChatStage(page).locator(".assistant-prose").last();
    await expect(prose.getByRole("button", { name: "service.yaml", exact: true })).toBeVisible({ timeout: 15_000 });
    await expect(prose.getByRole("button", { name: "$scratch/summary.yaml", exact: true })).toBeVisible();
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Harness reply." });
  }

  const stream = liveChatStage(page);
  const editorContent = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  const tree = page.getByTestId("files-tree");

  await stream.getByRole("button", { name: "service.yaml", exact: true }).click();
  await expect(editorContent).toContainText("attached-service", { timeout: 15_000 });

  await returnToChat(page, sessionId);
  await stream.getByRole("button", { name: "$scratch/summary.yaml", exact: true }).click();
  await expect(editorContent).toContainText("owner: scratch", { timeout: 15_000 });
  await expect(tree.getByTestId("files-tree-dir").filter({ hasText: "@scratch" })).toBeVisible();
  await expect(tree.locator('.den-files-tree__label--file[aria-current="true"]').filter({ hasText: "summary.yaml" })).toBeVisible({ timeout: 15_000 });
  await page.screenshot({ path: testInfo.outputPath("attached-repo-scratch-open.png") });

  const clientErrors = sourceResponses.filter((r) => r.status >= 400 && r.status < 500);
  expect(clientErrors, JSON.stringify(sourceResponses)).toEqual([]);
});
