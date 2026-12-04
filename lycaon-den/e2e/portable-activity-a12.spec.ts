import { mkdirSync } from "node:fs";
import path from "node:path";
import { expect, type Page } from "@playwright/test";
import {
  activateProject,
  apiJson,
  apiPostPrompt,
  bootstrapChatSession,
  gotoShell,
  liveChatStage,
  openSessionRow,
  seedAppState,
  settledChatSessionId,
  waitForSessionReady,
  webE2e,
} from "./helpers.ts";
import { manualHarnessTools } from "./manual-harness-tools.ts";

type PendingTurn = { pending: boolean; id: string; session_id: string; tools?: string[] };

async function expandActivitySpanIfCollapsed(page: Page) {
  const span = liveChatStage(page).getByTestId("activity-span-card").last();
  await expect(span).toBeVisible({ timeout: 20_000 });
  if ((await span.getAttribute("data-expanded")) !== "true") {
    await span.locator(":scope > .den-transcript-disclosure-header").click();
  }
  await expect(span).not.toHaveAttribute("data-animating", "true", { timeout: 10_000 });
}

webE2e("A12: single registered python call stays visible with one row across quiet, verbose, running, settled, and fresh views", async ({ browser, page, request }, testInfo) => {
  webE2e.setTimeout(180_000);
  await page.setViewportSize({ width: 1280, height: 800 });

  const captureDir = process.env.PW_A12_CAPTURE_DIR;
  if (captureDir) {
    mkdirSync(captureDir, { recursive: true });
  }
  const snap = async (target: Page, name: string) => {
    const outPath = testInfo.outputPath(name);
    await target.screenshot({ path: outPath, fullPage: false });
    await testInfo.attach(name, { path: outPath, contentType: "image/png" });
    if (captureDir) {
      await target.screenshot({ path: path.join(captureDir, name), fullPage: false });
    }
  };

  // Quiet view (Page 1) opens the session first.
  const project = await bootstrapChatSession(page, request, { debug: { verboseMode: false } });
  const sessionId = await settledChatSessionId(page);

  // Verbose view (Page 2) opens the exact same session in a separate browser context before execution starts.
  const verboseCtx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const verbosePage = await verboseCtx.newPage();
  await seedAppState(verbosePage, { debug: { verboseMode: true } });
  await gotoShell(verbosePage);
  await activateProject(verbosePage, project.id);
  await openSessionRow(verbosePage, sessionId);

  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });

  try {
    const prompt = await apiPostPrompt(request, sessionId, {
      text: "Run one registered Python check and report completion.",
    });
    expect(prompt.ok(), await prompt.text()).toBe(true);

    const driver = manualHarnessTools(request, sessionId);
    const title = "Check live visibility";
    const callId = await driver.invoke("python", {
      purpose: title,
      code: "import time\ntime.sleep(5)\nopen('a12_live_check.txt', 'w').write('ok\\n')",
    });

    // 1. Running state in quiet view: visible, one row, same title.
    await expandActivitySpanIfCollapsed(page);
    const quietRunning = liveChatStage(page).locator('[data-tool="python"]');
    await expect(quietRunning).toHaveCount(1, { timeout: 15_000 });
    await expect(quietRunning.first()).toBeVisible();
    await expect(quietRunning.first()).toContainText(title);
    await expect(quietRunning.first()).toHaveAttribute("data-status", "running");
    await snap(page, "a12-01-running-quiet.png");

    // 2. Running state in verbose view: visible, one row, same title.
    await expandActivitySpanIfCollapsed(verbosePage);
    const verboseRunning = liveChatStage(verbosePage).locator('[data-tool="python"]');
    await expect(verboseRunning).toHaveCount(1, { timeout: 15_000 });
    await expect(verboseRunning.first()).toBeVisible();
    await expect(verboseRunning.first()).toContainText(title);
    await expect(verboseRunning.first()).toHaveAttribute("data-status", "running");
    await snap(verbosePage, "a12-02-running-verbose.png");

    // Wait for the real staged Python guest to finish cleanly and settle the assistant turn.
    await driver.completed(callId);
    const pending = await apiJson<PendingTurn>(request, "GET", `/harness/llm/pending?wait=30000&session_id=${sessionId}`);
    expect(pending.pending).toBe(true);
    await apiJson(request, "POST", "/harness/llm/respond", {
      id: pending.id,
      content: "Live visibility check completed.",
    });
    await waitForSessionReady(request, sessionId);

    // 3. Settled state in quiet view: same title, one row, done.
    await expandActivitySpanIfCollapsed(page);
    const quietSettled = liveChatStage(page).locator('[data-tool="python"]');
    await expect(quietSettled).toHaveCount(1, { timeout: 15_000 });
    await expect(quietSettled.first()).toContainText(title);
    await expect(quietSettled.first()).toHaveAttribute("data-status", "done", { timeout: 15_000 });
    await snap(page, "a12-03-settled-quiet.png");

    // 4. Settled state in verbose view: same title, one row, done.
    await expandActivitySpanIfCollapsed(verbosePage);
    const verboseSettled = liveChatStage(verbosePage).locator('[data-tool="python"]');
    await expect(verboseSettled).toHaveCount(1, { timeout: 15_000 });
    await expect(verboseSettled.first()).toContainText(title);
    await expect(verboseSettled.first()).toHaveAttribute("data-status", "done", { timeout: 15_000 });
    await snap(verbosePage, "a12-04-settled-verbose.png");

    // 5. Fresh view opened cold against the settled session: same title, one row, done.
    const freshCtx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    try {
      const freshPage = await freshCtx.newPage();
      await seedAppState(freshPage, { debug: { verboseMode: false } });
      await gotoShell(freshPage);
      await activateProject(freshPage, project.id);
      await openSessionRow(freshPage, sessionId);
      await expandActivitySpanIfCollapsed(freshPage);
      const freshRows = liveChatStage(freshPage).locator('[data-tool="python"]');
      await expect(freshRows).toHaveCount(1, { timeout: 15_000 });
      await expect(freshRows.first()).toContainText(title);
      await expect(freshRows.first()).toHaveAttribute("data-status", "done", { timeout: 15_000 });
      await snap(freshPage, "a12-05-fresh-view.png");
    } finally {
      await freshCtx.close();
    }
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true }).catch(() => undefined);
    await verboseCtx.close();
  }
});
