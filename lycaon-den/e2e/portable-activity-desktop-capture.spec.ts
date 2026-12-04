import { mkdirSync } from "node:fs";
import path from "node:path";
import { expect } from "@playwright/test";
import type { CommandActivity, CommandProgramReceipt } from "../src/api/types.ts";
import {
  apiSeedSessionTranscript,
  bootstrapChatSession,
  liveChatStage,
  modelIndependentWebE2e,
  settledChatSessionId,
  transcriptMessages,
} from "./helpers.ts";

modelIndependentWebE2e("portable activity desktop capture during execution, settlement, receipt view, and restart", async ({ page, request }, testInfo) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await bootstrapChatSession(page, request);
  const session = await settledChatSessionId(page);
  const captureDir = process.env.PW_DESKTOP_CAPTURE_DIR;
  if (captureDir) {
    mkdirSync(captureDir, { recursive: true });
  }
  const snap = async (name: string) => {
    const outPath = testInfo.outputPath(name);
    await page.screenshot({ path: outPath, fullPage: false });
    await testInfo.attach(name, { path: outPath, contentType: "image/png" });
    if (captureDir) {
      await page.screenshot({ path: path.join(captureDir, name), fullPage: false });
    }
  };

  const assistantId = crypto.randomUUID();
  const cmdCallId = crypto.randomUUID();
  const pyOkCallId = crypto.randomUUID();
  const pyFailCallId = crypto.randomUUID();
  const receiptId = crypto.randomUUID();

  // Route for Python receipt document so clicking the Receipt link opens a deterministic settled receipt.
  const receiptRows = [
    JSON.stringify({ kind: "program", execution_id: receiptId, exit_code: 0, clean_completion: true, started_at: "2026-12-03T12:00:00Z", completed_at: "2026-12-03T12:00:01Z" }),
    JSON.stringify({ kind: "read", target: { root_id: "root-main", rel_path: "src/renderer.go" }, bytes_delivered: 4096 }),
    JSON.stringify({ kind: "change", operation: "write", target: { root_id: "root-main", rel_path: "src/renderer.go" } }),
    JSON.stringify({ kind: "change", operation: "write", target: { root_id: "root-main", rel_path: "src/renderer_test.go" } }),
  ];
  const receiptRevision = "a".repeat(64);
  await page.route("**/program-receipt-document**", (route) => {
    const url = route.request().url();
    if (url.includes("/search")) {
      return route.fulfill({
        json: {
          revision: receiptRevision,
          total_matches: 1,
          matches: [{ row: 2, line: receiptRows[2], match_start: 0, match_end: 8 }],
        },
      });
    }
    return route.fulfill({
      json: {
        revision: receiptRevision,
        total_rows: receiptRows.length,
        start_row: 0,
        end_row: receiptRows.length,
        rows: receiptRows,
      },
    });
  });

  // 1. Running state: Python call visible while running in both quiet and verbose chat (A12).
  await apiSeedSessionTranscript(request, session, transcriptMessages([
    {
      id: assistantId,
      role: "assistant",
      content: "",
      ord: 1,
      tool_calls: [
        {
          id: pyOkCallId,
          name: "python",
          args: { purpose: "Update the renderer", code: "open('src/renderer.go','w').write('ok')" },
          action: {
            label: "Update the renderer",
            status: "running",
            ran: { text: "open('src/renderer.go','w').write('ok')", noun: "command" },
            facts: [],
            row: [],
            links: [],
          },
        },
      ],
      created_at: "2026-12-03T12:00:00Z",
    },
  ]));

  const runningGroup = liveChatStage(page).getByTestId("activity-span-card").first();
  await expect(runningGroup).toBeVisible();
  if ((await runningGroup.getAttribute("data-expanded")) !== "true") {
    await runningGroup.locator(":scope > .den-transcript-disclosure-header").click();
  }
  const runningPy = runningGroup.locator('[data-tool="python"]').first();
  await expect(runningPy).toBeVisible();
  await expect(runningPy).toContainText("Update the renderer");
  await expect(runningPy).toContainText("Running");
  await snap("01-running-quiet.png");

  // 2. Settled state: compound command + succeeded Python call (2 files + Receipt link) + failed Python call (Exited 1 · 2 files, error).
  const activities: CommandActivity[] = [
    {
      id: "act-proc-ok",
      group: "Running programs",
      phase: "execute",
      label: "Run process",
      subject: "/usr/bin/swift test --filter Renderer",
      process_target: "swift test --filter Renderer",
      state: "completed",
      outcome: "Exited 0",
      status_code: 0,
      execution_ids: ["act-proc-ok"],
      spans: [],
      steps: [{ id: "act-proc-ok", command: "swift test --filter Renderer", count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Exited 0" }],
    },
    {
      id: "act-proc-fail",
      group: "Running programs",
      phase: "execute",
      label: "Run process",
      subject: "docker build .",
      process_target: "docker build .",
      state: "failed",
      outcome: "Exited 1",
      status_code: 1,
      execution_ids: ["act-proc-fail"],
      spans: [],
      steps: [{ id: "act-proc-fail", command: "docker build .", count: 1, running: 0, waiting: 0, failed: 1, refused: 0, interrupted: 0, state: "failed", outcome: "Exited 1" }],
    },
  ];
  const program: CommandProgramReceipt = {
    id: crypto.randomUUID(),
    parent_receipt_id: crypto.randomUUID(),
    language_version: 1,
    catalog_digest: "catalog",
    source_digest: "source",
    source_ref: "source",
    state: "failed",
    detail_ref: "detail",
    progress_state: "unchanged",
    started_at: "2026-12-03T12:00:00Z",
    activities,
  };
  await page.route("**/program-receipts/**", (route) => route.fulfill({ json: { program, executions: [], nodes: [], executions_omitted: 0, nodes_omitted: 0 } }));

  await apiSeedSessionTranscript(request, session, transcriptMessages([
    {
      id: assistantId,
      role: "assistant",
      content: "",
      ord: 1,
      tool_calls: [
        { id: cmdCallId, name: "command", args: { command: "swift test --filter Renderer && docker build ." } },
        { id: pyOkCallId, name: "python", args: { purpose: "Update the renderer", code: "open('src/renderer.go','w').write('ok')" } },
        { id: pyFailCallId, name: "python", args: { purpose: "Check invoice pagination", code: "raise SystemExit(1)" } },
      ],
      created_at: "2026-12-03T12:00:00Z",
    },
    {
      id: crypto.randomUUID(),
      role: "tool",
      content: "",
      ord: 2,
      tool_result: {
        tool: "command",
        tool_call_id: cmdCallId,
        assistant_message_id: assistantId,
        tool_args: { command: "swift test --filter Renderer && docker build ." },
        content: "",
        outcome: "error",
        command_program: program,
      },
      created_at: "2026-12-03T12:00:01Z",
    },
    {
      id: crypto.randomUUID(),
      role: "tool",
      content: "{}",
      ord: 3,
      tool_result: {
        tool: "python",
        tool_call_id: pyOkCallId,
        assistant_message_id: assistantId,
        tool_args: { purpose: "Update the renderer", code: "open('src/renderer.go','w').write('ok')" },
        content: "{}",
        outcome: "completed",
        python_receipt_id: receiptId,
        action: {
          label: "Update the renderer",
          status: "done",
          ran: { text: "open('src/renderer.go','w').write('ok')", noun: "command" },
          facts: [
            { kind: "result", outcome: "passed", exit_code: 0 },
            { kind: "changed", files: 2 },
          ],
          row: ["changed"],
          links: [{ kind: "receipt", receipts: [{ program_id: receiptId, activity_id: "" }] }],
        },
      },
      created_at: "2026-12-03T12:00:02Z",
    },
    {
      id: crypto.randomUUID(),
      role: "tool",
      content: "{}",
      ord: 4,
      tool_result: {
        tool: "python",
        tool_call_id: pyFailCallId,
        assistant_message_id: assistantId,
        tool_args: { purpose: "Check invoice pagination", code: "raise SystemExit(1)" },
        content: "{}",
        outcome: "completed",
        action: {
          label: "Check invoice pagination",
          status: "error",
          ran: { text: "raise SystemExit(1)", noun: "command" },
          facts: [
            { kind: "result", outcome: "failed", exit_code: 1 },
            { kind: "changed", files: 2 },
          ],
          row: ["result", "changed"],
          links: [],
        },
      },
      created_at: "2026-12-03T12:00:03Z",
    },
  ]));

  const group = liveChatStage(page).getByTestId("activity-span-card").first();
  await expect(group).toBeVisible();
  if ((await group.getAttribute("data-expanded")) !== "true") {
    await group.locator(":scope > .den-transcript-disclosure-header").click();
  }
  const pyRows = liveChatStage(page).locator('[data-tool="python"]');
  await expect(pyRows).toHaveCount(2);
  await expect(pyRows.nth(0)).toContainText("Update the renderer");
  await expect(pyRows.nth(0)).toHaveAttribute("data-status", "completed");
  await expect(pyRows.nth(1)).toContainText("Check invoice pagination");
  await expect(pyRows.nth(1)).toHaveAttribute("data-status", "error");
  await snap("02-settled-chat.png");

  // 3. Open the first Python card and click its Receipt link (A20).
  await pyRows.nth(0).locator(":scope > .den-transcript-disclosure-header").click();
  const receiptButton = pyRows.nth(0).getByRole("button", { name: /receipt/i });
  await expect(receiptButton).toBeVisible();
  const receiptLoaded = page.waitForResponse((res) => res.url().includes("program-receipt-document") && res.status() === 200);
  await receiptButton.click();
  await receiptLoaded;
  await snap("03-receipt-opened.png");

  // 4. Reload / restart view and verify identical titles, statuses, targets, and Receipt link (A12 + A20).
  await page.reload();
  const groupAfter = liveChatStage(page).getByTestId("activity-span-card").first();
  await expect(groupAfter).toBeVisible();
  if ((await groupAfter.getAttribute("data-expanded")) !== "true") {
    await groupAfter.locator(":scope > .den-transcript-disclosure-header").click();
  }
  const pyAfter = liveChatStage(page).locator('[data-tool="python"]');
  await expect(pyAfter).toHaveCount(2);
  await expect(pyAfter.nth(0)).toContainText("Update the renderer");
  await expect(pyAfter.nth(0)).toHaveAttribute("data-status", "completed");
  await expect(pyAfter.nth(1)).toContainText("Check invoice pagination");
  await expect(pyAfter.nth(1)).toHaveAttribute("data-status", "error");
  await snap("04-after-restart.png");
});
