import { mkdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import { expect } from "@playwright/test";
import type { CommandActivity, CommandProgramReceipt, CommandProgramReceiptPage } from "../src/api/types.ts";
import {
  activateProject, apiAttachProjectRoot, apiCreateProjectWithRoot,
  apiSeedSessionTranscript, e2eTempDir, gotoShell, liveChatStage,
  modelIndependentWebE2e, settledChatSessionId, transcriptMessages,
  bootstrapChatSession, webE2e,
} from "./helpers.ts";

for (const target of [".", "src", "@other/src"]) {
  modelIndependentWebE2e(`tool path ${target} selects its folder without opening a file tab`, async ({ page, request }, testInfo) => {
    const primary = e2eTempDir(request, "tool-path-primary");
    mkdirSync(path.join(primary, "src"));
    writeFileSync(path.join(primary, "src", "entry.txt"), primary);
    const created = await apiCreateProjectWithRoot(request, primary, "Tool path navigation");
    let project = created;
    if (target.startsWith("@")) {
      const secondary = e2eTempDir(request, "tool-path-secondary");
      mkdirSync(path.join(secondary, "src"));
      writeFileSync(path.join(secondary, "src", "entry.txt"), secondary);
      project = await apiAttachProjectRoot(request, created.id, secondary, "other");
    }
    await gotoShell(page);
    await activateProject(page, project.id);
    const sessionId = await settledChatSessionId(page);
    const assistantId = crypto.randomUUID();
    const callId = crypto.randomUUID();
    await apiSeedSessionTranscript(request, sessionId, transcriptMessages([
      { id: assistantId, role: "assistant", content: "", ord: 1, created_at: "2026-09-15T12:00:00Z",
        tool_calls: [{ id: callId, name: "summarize", args: { path: target } }] },
      { id: crypto.randomUUID(), role: "tool", content: "Directory summary", ord: 2, created_at: "2026-09-15T12:00:01Z",
        tool_result: { tool: "summarize", tool_call_id: callId,
          assistant_message_id: assistantId, tool_args: { path: target },
          content: "Directory summary", outcome: "completed" } },
    ]));
    const stream = liveChatStage(page);
    const activity = stream.getByTestId("activity-span-card").first();
    await expect(activity).toBeVisible();
    if (await activity.getAttribute("data-expanded") !== "true") await activity.locator(":scope > .den-transcript-disclosure-header").click();
    const card = stream.locator(`[data-testid="action-card"][data-tool-call-id="${callId}"]`);
    await expect(card).toBeVisible();
    if (await card.getAttribute("data-expanded") !== "true") await card.locator(":scope > .den-transcript-disclosure-header").click();
    const link = card.getByTestId("action-opener").getByTestId("source-path-link");
    await expect(link).toHaveText("Open in Files");
    await link.click();
    const rootId = target.startsWith("@")
      ? project.roots.find((root) => root.label === "other")!.id
      : created.roots[0]!.id;
    const relative = target === "." ? "." : "src";
    const folder = page.locator(`.den-files-tree__label--dir[data-root="${rootId}"][data-path="${relative}"][aria-current="true"]`).first();
    await expect(folder).toBeVisible({ timeout: 30_000 });
    await expect(page.getByTestId("files-tab")).toHaveCount(0);
    await page.screenshot({ path: testInfo.outputPath("folder-navigation.png") });
  });
}

modelIndependentWebE2e("ambiguous legacy tool path across two roots opens the navigation chooser", async ({ page, request }) => {
  const primary = e2eTempDir(request, "tool-path-ambig-primary");
  const secondary = e2eTempDir(request, "tool-path-ambig-secondary");
  for (const root of [primary, secondary]) {
    mkdirSync(path.join(root, "src"));
    writeFileSync(path.join(root, "src", "entry.txt"), root);
  }
  const created = await apiCreateProjectWithRoot(request, primary, "Ambiguous tool path navigation");
  const project = await apiAttachProjectRoot(request, created.id, secondary, "other");
  await gotoShell(page);
  await activateProject(page, project.id);
  const sessionId = await settledChatSessionId(page);
  const assistantId = crypto.randomUUID();
  const callId = crypto.randomUUID();
  await apiSeedSessionTranscript(request, sessionId, transcriptMessages([
    { id: assistantId, role: "assistant", content: "", ord: 1, created_at: "2026-09-15T12:00:00Z",
      tool_calls: [{ id: callId, name: "summarize", args: { path: "src" } }] },
    { id: crypto.randomUUID(), role: "tool", content: "Directory summary", ord: 2, created_at: "2026-09-15T12:00:01Z",
      tool_result: { tool: "summarize", tool_call_id: callId,
        assistant_message_id: assistantId, tool_args: { path: "src" },
        content: "Directory summary", outcome: "completed" } },
  ]));
  const stream = liveChatStage(page);
  const activity = stream.getByTestId("activity-span-card").first();
  await expect(activity).toBeVisible();
  if (await activity.getAttribute("data-expanded") !== "true") await activity.locator(":scope > .den-transcript-disclosure-header").click();
  const card = stream.locator(`[data-testid="action-card"][data-tool-call-id="${callId}"]`);
  await expect(card).toBeVisible();
  if (await card.getAttribute("data-expanded") !== "true") await card.locator(":scope > .den-transcript-disclosure-header").click();
  const link = card.getByTestId("action-opener").getByTestId("source-path-link");
  await expect(link).toHaveText("Open in Files");
  await link.click();

  const chooser = page.getByTestId("navigation-chooser");
  await expect(chooser).toBeVisible({ timeout: 15_000 });
  const otherChoice = chooser.locator(".den-context-menu__item").filter({ hasText: "@other/src" });
  await expect(otherChoice).toBeVisible();
  await otherChoice.click();
  const otherRootId = project.roots.find((root) => root.label === "other")!.id;
  await expect(
    page.locator(`.den-files-tree__label--dir[data-root="${otherRootId}"][data-path="src"][aria-current="true"]`).first(),
  ).toBeVisible({ timeout: 30_000 });
  await expect(page.getByTestId("files-tab")).toHaveCount(0);
});

const programId = "6f7d0a8e-1b2c-4d3e-8f90-112233445566";

const program: CommandProgramReceipt = {
  id: programId,
  parent_receipt_id: "0d1e2f3a-4b5c-4d6e-8f70-8192a3b4c5d6",
  language_version: 1,
  catalog_digest: "catalog",
  source_digest: "source",
  source_ref: "output:exact-program",
  state: "failed",
  status_code: 1,
  stop_code: "HTTP_REQUEST_FAILED",
  detail_ref: "output:program-detail",
  progress_state: "unchanged",
  started_at: "2026-10-20T10:00:00Z",
  settled_at: "2026-10-20T10:00:02Z",
};

const receiptPage: CommandProgramReceiptPage = {
  program,
  executions: [
    { id: "e1", program_id: programId, node_id: "n1", parent_execution_id: "root", owner: "files", lifecycle: "synchronous", definition_digest: "d", arguments_digest: "a", arguments_ref: "output:a1", native_command: "cat", effect_classes: ["read_only"], command: "cat input.json", state: "completed", owner_started: true, owner_invoked: true, status_code: 0, complete: true, publication_eligible: true, output_publishable: true, effect_certainty: "none", detail_ref: "output:d1" },
    { id: "e2", program_id: programId, node_id: "n2", parent_execution_id: "root", owner: "files", lifecycle: "synchronous", definition_digest: "d", arguments_digest: "a", arguments_ref: "output:a2", native_command: "write", effect_classes: ["mutation"], command: "cat > report.txt <<EOF ...", state: "completed", owner_started: true, owner_invoked: true, status_code: 0, complete: true, publication_eligible: true, output_publishable: true, effect_certainty: "completed", accepted_revision: "r7", published_revision: "r7", detail_ref: "output:d2" },
    { id: "e3", program_id: programId, node_id: "n3", parent_execution_id: "root", owner: "http", lifecycle: "synchronous", definition_digest: "d", arguments_digest: "a", arguments_ref: "output:a3", native_command: "curl", effect_classes: ["network_egress"], command: "curl -X POST https://example.test/upload", state: "failed", owner_started: true, owner_invoked: true, status_code: 1, stop_code: "HTTP_REQUEST_FAILED", complete: false, publication_eligible: false, output_publishable: false, effect_certainty: "unknown", detail_ref: "output:d3" },
  ],
  nodes: [
    { id: "n1", source_unit_id: "submitted", start_byte: 0, end_byte: 14, line: 1, column: 1, state: "reached" },
    { id: "n2", source_unit_id: "submitted", start_byte: 15, end_byte: 40, line: 2, column: 1, state: "reached" },
    { id: "n3", source_unit_id: "submitted", start_byte: 60, end_byte: 99, line: 5, column: 1, state: "reached" },
    { id: "n4", source_unit_id: "submitted", start_byte: 100, end_byte: 120, line: 6, column: 1, state: "not_started" },
  ],
  executions_omitted: 0,
  nodes_omitted: 0,
};

webE2e.describe("command action card", () => {
  webE2e("names a failed program's stop and opens its retained receipts", async ({ page, request }) => {
    await page.route(`**/v1/sessions/*/program-receipts/${programId}*`, (route) =>
      route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(receiptPage) }));
    await bootstrapChatSession(page, request);
    const sessionId = ((await liveChatStage(page).getByTestId("chat-stream").getAttribute("data-session-id")) ?? "").trim();
    expect(sessionId).toBeTruthy();
    const assistantMessageId = crypto.randomUUID();
    const source = "cat input.json\ncat > report.txt <<EOF\nquarterly totals\nEOF\ncurl -X POST https://example.test/upload\necho done";
    await apiSeedSessionTranscript(request, sessionId, transcriptMessages([
      { id: crypto.randomUUID(), role: "user", content: "Write the report and upload it.", created_at: "2026-10-20T10:00:00Z", seq: 1, ord: 1 },
      { id: assistantMessageId, role: "assistant", content: "", status: "complete", created_at: "2026-10-20T10:00:01Z", seq: 2, ord: 2, tool_calls: [{ id: "call_command_1", name: "command", args: { command: source } }] },
      {
        id: crypto.randomUUID(), role: "tool", content: "Code: HTTP_REQUEST_FAILED", created_at: "2026-10-20T10:00:02Z", seq: 3, ord: 3,
        tool_result: {
          tool_call_id: "call_command_1", assistant_message_id: assistantMessageId, tool: "command", tool_args: { command: source }, content: "Code: HTTP_REQUEST_FAILED", outcome: "rejected",
          command_program: program,
          feedback: [{ code: "HTTP_REQUEST_FAILED", details: { native_operation: "http_request", operation_source_line: 5, operation_source_column: 1 } }],
        },
      },
    ]));
    const stream = liveChatStage(page).locator(`[data-testid="chat-stream"][data-session-id="${sessionId}"]`);
    await stream.getByTestId("activity-span-card").locator(":scope > .den-transcript-disclosure-header").click();
    const card = stream.getByTestId("action-card");
    await expect(card).toHaveCount(1);
    if (await card.getAttribute("data-expanded") !== "true") await card.locator(":scope > .den-transcript-disclosure-header").click();
    const body = card.getByTestId("action-card-body");
    await expect(body.getByTestId("action-ran")).toContainText("cat input.json");
    await expect(body.getByTestId("action-facts")).toContainText("HTTP_REQUEST_FAILED");
    await expect(body.getByTestId("action-link-input")).toBeVisible();
    await body.getByTestId("action-link-receipt").click();
    await expect(page.getByText("curl -X POST https://example.test/upload").last()).toBeVisible();
    await expect(body.locator("details")).toHaveCount(0);
  });
});

for (const groups of [
 ["Running programs", "Running programs"],
 ["Reading files", "Running programs", "Reading files", "Running tests", "Editing files"],
]) {
const mixed = new Set(groups).size > 1;
modelIndependentWebE2e(`command activities contain long text at narrow card widths (${mixed ? "mixed" : "repeated"})`, async ({ page, request }, testInfo) => {
 await bootstrapChatSession(page, request);
 const session = await settledChatSessionId(page);
 const assistant = crypto.randomUUID();
 const call = crypto.randomUUID();
 const source = `cd /${"long-directory/".repeat(30)} && cargo build && cargo test`;
 const facts: CommandActivity[] = groups.map((group, index) => {
  const id = `action-${index}`;
  return { id, group, headline_tier: 1, label: "Run process", subject: `${id}-${"x".repeat(256)}`, directory: `/${"directory/".repeat(24)}`, state: "completed", outcome: "Exited 0", status_code: 0, execution_ids: [id], spans: [], steps: [{id, command: id, count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Finished"}] };
 });
 const program: CommandProgramReceipt = { id: crypto.randomUUID(), parent_receipt_id: crypto.randomUUID(), language_version: 1, catalog_digest: "catalog", source_digest: "source", source_ref: "source", state: "completed", detail_ref: "detail", progress_state: "unchanged", started_at: "2026-10-30T10:00:00Z", activities: facts };
 await page.route("**/program-receipts/**", route => route.fulfill({ json: { program, executions: [], nodes: [], executions_omitted: 0, nodes_omitted: 0 } }));
 await apiSeedSessionTranscript(request, session, transcriptMessages([
  { id: assistant, role: "assistant", content: "", ord: 1, tool_calls: [{ id: call, name: "command", args: { command: source } }], created_at: "2026-10-30T10:00:00Z" },
  { id: crypto.randomUUID(), role: "tool", content: "", ord: 2, tool_result: { tool: "command", tool_call_id: call, assistant_message_id: assistant, tool_args: { command: source }, content: "", outcome: "completed", command_program: program }, created_at: "2026-10-30T10:00:01Z" },
 ]));
 const group = liveChatStage(page).getByTestId("activity-span-card").first();
 await expect(group).toBeVisible();
 const header = group.locator(":scope > .den-transcript-disclosure-header");
 const sequence = header.locator(".den-activity-span-hint");
 await expect(group).toHaveAttribute("data-count", String(groups.length));
 if (mixed) {
  await expect(sequence).toHaveText("Reading files → Running programs → Running tests · +1");
 } else {
  await expect(sequence).toHaveText("");
 }
 for (const width of ["12rem", "48rem"]) {
  await group.evaluate((element, width) => { element.style.width = width; element.style.maxWidth = width; }, width);
  const count = header.locator(".den-activity-span-count");
  if (width === "12rem") await expect(count).toBeHidden();
  else await expect(count).toBeVisible();
  const chip = await header.locator(".den-activity-span-chip").boundingBox();
  const bounds = await header.boundingBox();
  const line = await sequence.boundingBox();
  expect(line!.height).toBeGreaterThan(0);
  expect(line!.x).toBeGreaterThanOrEqual(chip!.x + chip!.width);
  expect(line!.y).toBeGreaterThanOrEqual(bounds!.y);
  expect(line!.y + line!.height).toBeLessThanOrEqual(bounds!.y + bounds!.height);
  expect(line!.x + line!.width).toBeLessThanOrEqual(bounds!.x + bounds!.width);
  if (mixed) {
   expect(await sequence.evaluate(el => el.scrollWidth > el.clientWidth)).toBe(width === "12rem");
  }
 }
 if (await group.getAttribute("data-expanded") !== "true") await group.locator(":scope > .den-transcript-disclosure-header").click();
 const rows = group.locator("[data-command-activity]");
 await expect(rows).toHaveCount(groups.length);
 const row = rows.last();
 for (const width of [320,420,680]) {
  await group.evaluate((element,width) => { element.style.width = `${width}px`; element.style.maxWidth = `${width}px`; },width);
  if (await row.getAttribute("data-expanded") !== "true") await row.locator(":scope > .den-transcript-disclosure-header").click();
  await expect(row.getByTestId("action-card-body")).toBeVisible();
  await expect.poll(() => group.evaluate(element => {
   const boundary = element.getBoundingClientRect();
   const selectors = [".den-tool-part-chicklet-main", ".den-tool-part-outcome", ".den-row-mark", '[data-testid="action-card-body"]', '[data-testid="action-ran"]', '[data-testid="action-ran-copy"]'];
   const children = selectors.flatMap(selector => [...element.querySelectorAll<HTMLElement>(selector)]);
   return children.length >= selectors.length && children.every(child => {
    const rect = child.getBoundingClientRect();
    return rect.left >= boundary.left-1 && rect.right <= boundary.right+1;
   });
  })).toBe(true);
  await expect(row.locator(":scope > .den-transcript-disclosure-header")).not.toContainText("x".repeat(64));
  const target = await row.getByTestId("action-ran").locator(".den-action-card__ran-text").evaluate(element => ({
   height: element.getBoundingClientRect().height, line: parseFloat(getComputedStyle(element).lineHeight), scroll: element.scrollWidth, client: element.clientWidth,
  }));
  expect(target.height).toBeGreaterThan(target.line * 1.5);
  expect(target.scroll).toBeLessThanOrEqual(target.client + 1);
  const name = await row.locator(".den-tool-part-name").boundingBox();
  const outcome = await row.locator(".den-tool-part-outcome").boundingBox();
  expect(outcome!.x).toBeGreaterThanOrEqual(name!.x + name!.width);
  await expect(row.locator("pre")).toHaveCount(0);
  await expect(row.getByTestId("action-link-input")).toBeVisible();
  for (const selector of [".den-tool-part-name", ".den-tool-part-outcome"]) {
   expect(await row.locator(selector).evaluate(element => element.scrollWidth <= element.clientWidth+1)).toBe(true);
  }
  await page.mouse.move(0,0);
  await page.getByTestId("den-tooltip").waitFor({state:"hidden"});
  await group.screenshot({ path: testInfo.outputPath(`activity-${width}.png`) });
 }
});
}

// A08: process rows show a muted target that gives up space before the title
// and outcome at both 320px and 680px while staying on one line.
modelIndependentWebE2e("process rows keep outcome visible and yield target space first at 320px and 680px", async ({ page, request }) => {
  await bootstrapChatSession(page, request);
  const session = await settledChatSessionId(page);
  const assistant = crypto.randomUUID();
  const call = crypto.randomUUID();
  const pyCall = crypto.randomUUID();
  const longTarget = `swift test --filter ${"VeryLongTargetSuiteName_".repeat(8)}`;
  const longPurpose = "Verify invoice pagination across multi-page ledgers and reconciliation r";
  const singleSpaceTarget = "grep 'a b' notes.txt";
  const doubleSpaceTarget = "grep 'a  b' notes.txt";
  const source = `/usr/bin/${longTarget}`;
  const facts: CommandActivity[] = [
    {
      id: "proc-1",
      group: "Running programs", headline_tier: 1,
      phase: "execute",
      label: "Run process",
      subject: source,
      process_target: longTarget,
      state: "completed",
      outcome: "Exited 0",
      status_code: 0,
      execution_ids: ["proc-1"],
      spans: [],
      steps: [{ id: "proc-1", command: source, count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Exited 0" }],
    },
    {
      id: "proc-space-1",
      group: "Running programs", headline_tier: 1,
      phase: "execute",
      label: "Run process",
      subject: singleSpaceTarget,
      process_target: singleSpaceTarget,
      state: "completed",
      outcome: "Exited 0",
      status_code: 0,
      execution_ids: ["proc-space-1"],
      spans: [],
      steps: [{ id: "proc-space-1", command: singleSpaceTarget, count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Exited 0" }],
    },
    {
      id: "proc-space-2",
      group: "Running programs", headline_tier: 1,
      phase: "execute",
      label: "Run process",
      subject: doubleSpaceTarget,
      process_target: doubleSpaceTarget,
      state: "completed",
      outcome: "Exited 0",
      status_code: 0,
      execution_ids: ["proc-space-2"],
      spans: [],
      steps: [{ id: "proc-space-2", command: doubleSpaceTarget, count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Exited 0" }],
    },
    {
      id: "read-1",
      group: "Reading files", headline_tier: 1,
      phase: "inspect",
      label: "Read file",
      subject: "src/main.go",
      state: "completed",
      outcome: "Finished",
      execution_ids: ["read-1"],
      spans: [],
      steps: [{ id: "read-1", command: "Read file · src/main.go", count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Finished" }],
    },
  ];
  const program: CommandProgramReceipt = {
    id: crypto.randomUUID(),
    parent_receipt_id: crypto.randomUUID(),
    language_version: 1,
    catalog_digest: "catalog",
    source_digest: "source",
    source_ref: "source",
    state: "completed",
    detail_ref: "detail",
    progress_state: "unchanged",
    started_at: "2026-10-30T10:00:00Z",
    activities: facts,
  };
  await page.route("**/program-receipts/**", (route) => route.fulfill({ json: { program, executions: [], nodes: [], executions_omitted: 0, nodes_omitted: 0 } }));
  await apiSeedSessionTranscript(request, session, transcriptMessages([
    {
      id: assistant,
      role: "assistant",
      content: "",
      ord: 1,
      tool_calls: [
        { id: call, name: "command", args: { command: source } },
        { id: pyCall, name: "python", args: { code: "raise SystemExit(1)", purpose: longPurpose } },
      ],
      created_at: "2026-10-30T10:00:00Z",
    },
    { id: crypto.randomUUID(), role: "tool", content: "", ord: 2, tool_result: { tool: "command", tool_call_id: call, assistant_message_id: assistant, tool_args: { command: source }, content: "", outcome: "completed", command_program: program }, created_at: "2026-10-30T10:00:01Z" },
    {
      id: crypto.randomUUID(),
      role: "tool",
      content: "{}",
      ord: 3,
      tool_result: {
        tool: "python",
        tool_call_id: pyCall,
        assistant_message_id: assistant,
        tool_args: { code: "raise SystemExit(1)", purpose: longPurpose },
        content: "{}",
        outcome: "completed",
        action: {
          label: longPurpose,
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
      created_at: "2026-10-30T10:00:02Z",
    },
  ]));
  const group = liveChatStage(page).getByTestId("activity-span-card").first();
  await expect(group).toBeVisible();
  if ((await group.getAttribute("data-expanded")) !== "true") {
    await group.locator(":scope > .den-transcript-disclosure-header").click();
  }
  const rows = group.locator("[data-command-activity]");
  await expect(rows).toHaveCount(4);
  const processRow = rows.nth(0);
  const singleSpaceRow = rows.nth(1);
  const doubleSpaceRow = rows.nth(2);
  const readRow = rows.nth(3);
  await expect(readRow.getByTestId("tool-part-target")).toHaveCount(0);
  const pythonRow = group.locator('[data-tool="python"]').first();
  await expect(pythonRow).toBeVisible();

  // Quoted single vs double interior spaces stay visually distinguishable (white-space: pre).
  const spaceWidths = await group.evaluate((groupEl) => {
    const targets = groupEl.querySelectorAll<HTMLElement>('[data-command-activity] .den-tool-part-target');
    const measureTextWidth = (el: HTMLElement) => {
      const range = document.createRange();
      range.selectNodeContents(el);
      return range.getBoundingClientRect().width;
    };
    return {
      whiteSpace: getComputedStyle(targets[1]!).whiteSpace,
      singleWidth: measureTextWidth(targets[1]!),
      doubleWidth: measureTextWidth(targets[2]!),
    };
  });
  expect(spaceWidths.whiteSpace).toBe("pre");
  expect(spaceWidths.doubleWidth).toBeGreaterThan(spaceWidths.singleWidth);

  for (const width of [320, 680]) {
    await group.evaluate((element, w) => { element.style.width = `${w}px`; element.style.maxWidth = `${w}px`; }, width);
    const metrics = await processRow.evaluate((rowEl) => {
      const groupRect = rowEl.closest<HTMLElement>('[data-testid="activity-span-card"]')!.getBoundingClientRect();
      const name = rowEl.querySelector<HTMLElement>(".den-tool-part-name")!;
      const target = rowEl.querySelector<HTMLElement>(".den-tool-part-target")!;
      const outcome = rowEl.querySelector<HTMLElement>(".den-tool-part-outcome")!;
      const header = rowEl.querySelector<HTMLElement>(":scope > .den-transcript-disclosure-header")!;
      const lineHeight = parseFloat(getComputedStyle(name).lineHeight) || 20;
      const nr = name.getBoundingClientRect();
      const tr = target.getBoundingClientRect();
      const or = outcome.getBoundingClientRect();
      return {
        groupRight: groupRect.right,
        headerHeight: header.getBoundingClientRect().height,
        lineHeight,
        nameHeight: nr.height,
        nameRight: nr.right,
        nameTop: nr.top,
        nameBottom: nr.bottom,
        nameClipped: name.scrollWidth > name.clientWidth + 1,
        targetHeight: tr.height,
        targetLeft: tr.left,
        targetRight: tr.right,
        targetWidth: tr.width,
        targetTop: tr.top,
        targetBottom: tr.bottom,
        targetClipped: target.scrollWidth > target.clientWidth + 1,
        outcomeHeight: or.height,
        outcomeLeft: or.left,
        outcomeRight: or.right,
        outcomeWidth: or.width,
        outcomeTop: or.top,
        outcomeBottom: or.bottom,
        outcomeClipped: outcome.scrollWidth > outcome.clientWidth + 1,
      };
    });
    expect(metrics.headerHeight).toBeLessThan(metrics.lineHeight * 2.5);
    expect(metrics.nameHeight).toBeLessThanOrEqual(metrics.lineHeight * 1.5);
    expect(metrics.targetHeight).toBeLessThanOrEqual(metrics.lineHeight * 1.5);
    expect(metrics.outcomeHeight).toBeLessThanOrEqual(metrics.lineHeight * 1.5);
    // All three text regions occupy the same single visual line.
    const overlapTop = Math.max(metrics.nameTop, metrics.targetTop, metrics.outcomeTop);
    const overlapBottom = Math.min(metrics.nameBottom, metrics.targetBottom, metrics.outcomeBottom);
    expect(overlapBottom).toBeGreaterThan(overlapTop);
    expect(metrics.targetLeft).toBeGreaterThanOrEqual(metrics.nameRight - 1);
    expect(metrics.outcomeLeft).toBeGreaterThanOrEqual(metrics.targetRight - 1);
    expect(metrics.outcomeRight).toBeLessThanOrEqual(metrics.groupRight + 1);
    expect(metrics.targetWidth).toBeGreaterThan(0);
    expect(metrics.outcomeWidth).toBeGreaterThan(0);
    expect(metrics.outcomeClipped).toBe(false);
    expect(metrics.targetClipped).toBe(true);
    expect(metrics.nameClipped).toBe(false);

    // Long Python purpose row also stays single-line and leaves room for the outcome.
    const pyMetrics = await pythonRow.evaluate((rowEl) => {
      const groupRect = rowEl.closest<HTMLElement>('[data-testid="activity-span-card"]')!.getBoundingClientRect();
      const name = rowEl.querySelector<HTMLElement>(".den-tool-part-name")!;
      const outcome = rowEl.querySelector<HTMLElement>(".den-tool-part-outcome")!;
      const header = rowEl.querySelector<HTMLElement>(":scope > .den-transcript-disclosure-header")!;
      const lineHeight = parseFloat(getComputedStyle(name).lineHeight) || 20;
      const nr = name.getBoundingClientRect();
      const or = outcome.getBoundingClientRect();
      return {
        groupRight: groupRect.right,
        headerHeight: header.getBoundingClientRect().height,
        lineHeight,
        nameHeight: nr.height,
        nameWidth: nr.width,
        nameRight: nr.right,
        nameTop: nr.top,
        nameBottom: nr.bottom,
        outcomeHeight: or.height,
        outcomeLeft: or.left,
        outcomeRight: or.right,
        outcomeWidth: or.width,
        outcomeTop: or.top,
        outcomeBottom: or.bottom,
        outcomeClipped: outcome.scrollWidth > outcome.clientWidth + 1,
      };
    });
    expect(pyMetrics.headerHeight).toBeLessThan(pyMetrics.lineHeight * 2.5);
    expect(pyMetrics.nameHeight).toBeLessThanOrEqual(pyMetrics.lineHeight * 1.5);
    expect(pyMetrics.outcomeHeight).toBeLessThanOrEqual(pyMetrics.lineHeight * 1.5);
    expect(Math.min(pyMetrics.nameBottom, pyMetrics.outcomeBottom)).toBeGreaterThan(Math.max(pyMetrics.nameTop, pyMetrics.outcomeTop));
    expect(pyMetrics.outcomeLeft).toBeGreaterThanOrEqual(pyMetrics.nameRight - 1);
    expect(pyMetrics.outcomeRight).toBeLessThanOrEqual(pyMetrics.groupRight + 1);
    expect(pyMetrics.nameWidth).toBeGreaterThan(0);
    expect(pyMetrics.outcomeWidth).toBeGreaterThan(0);
    expect(pyMetrics.outcomeClipped).toBe(false);
  }
  expect(await singleSpaceRow.getByTestId("tool-part-target").textContent()).toBe(singleSpaceTarget);
  expect(await doubleSpaceRow.getByTestId("tool-part-target").textContent()).toBe(doubleSpaceTarget);
});
