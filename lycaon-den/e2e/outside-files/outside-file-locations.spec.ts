import { mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import path from "node:path";
import { expect } from "@playwright/test";
import type { CheckpointListResponse, OpenedOutsideFile, SessionTranscriptPage } from "../../src/api/types.ts";
import {
  apiConfig,
  apiJson,
  apiPostPrompt,
  bootstrapActiveProject,
  e2eTempDir,
  e2eUniqueLabel,
  liveChatStage,
  sendChatPrompt,
  settledChatSessionId,
  waitForChatComposerReady,
  webE2e,
} from "../helpers.ts";
import { manualHarnessTools } from "../manual-harness-tools.ts";

webE2e("Outside locations follow the chat while a dirty file stays open", async ({ page, request }) => {
  const filename = "outside-notes.txt";
  const outside = path.join(e2eTempDir(request, "outside-locations"), filename);
  const root = e2eTempDir(request, "outside-locations-project");
  writeFileSync(outside, "Original notes\n");
  writeFileSync(path.join(root, "project.txt"), "Project notes\n");
  const project = await bootstrapActiveProject(page, request, root, e2eUniqueLabel("Outside file locations"));
  await sendChatPrompt(page, "Keep these notes handy.");
  await expect(liveChatStage(page).getByText("Harness reply.", { exact: true })).toBeVisible();
  const first = await settledChatSessionId(page);
  const picked = await apiJson<OpenedOutsideFile>(request, "POST", `/v1/projects/${project.id}/source/outside-files`, {
    session_id: first,
    path: outside,
  });
  await page.getByTestId("project-files-entry").click();

  const tree = page.getByTestId("files-tree");
  const outsideLocation = tree.locator(`[data-testid="files-tree-dir"][data-root="${picked.location.id}"]`);
  await expect(tree.getByTestId("files-tree-outside-section")).toHaveText("Outside project");
  await expect(outsideLocation).toBeVisible();
  await expect(outsideLocation.getByTestId("files-tree-dir-toggle")).toHaveAttribute("aria-expanded", "false");
  await outsideLocation.getByTestId("files-tree-dir-toggle").click();
  await tree.getByTestId("files-tree-file").filter({ hasText: filename }).dblclick();

  const content = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  await expect(content).toContainText("Original notes");
  await content.click();
  await page.keyboard.press("ControlOrMeta+A");
  await page.keyboard.insertText("Unsaved notes");
  const save = page.getByTestId("files-editor-save");
  await expect(save).toBeEnabled();

  await page.getByTestId("new-chat-btn").click();
  await expect.poll(() => settledChatSessionId(page), { timeout: 90_000 }).not.toBe(first);
  await page.getByTestId("project-files-entry").click();
  await expect(tree.getByTestId("files-tree-file").filter({ hasText: "project.txt" })).toBeVisible();
  await expect(outsideLocation).toHaveCount(0);
  await expect(content).toContainText("Unsaved notes");
  expect(readFileSync(outside, "utf8")).toBe("Original notes\n");

  const { apiUrl, token } = apiConfig();
  const deleted = await request.delete(`${apiUrl}/v1/sessions/${first}`, {
    headers: { Authorization: `Bearer ${token}` },
  });
  expect(deleted.status(), await deleted.text()).toBe(204);
  await expect(content).toContainText("Unsaved notes");

  await save.click();
  await expect.poll(() => readFileSync(outside, "utf8")).toBe("Unsaved notes");
});

webE2e("An outside text edit opens the recorded file from chat", async ({ page, request }) => {
  const folder = realpathSync(process.env.LYCAON_E2E_DOCKER_STACK === "1"
    ? e2eTempDir(request, "outside-diff-path")
    : mkdtempSync(path.join(process.env.PW_TEST_HOST_HOME ?? homedir(), "paintedwolf-outside-diff-")));
  const destination = path.join(folder, "outside-report.txt");
  try {
    writeFileSync(destination, "Original report\n");
    const root = e2eTempDir(request, "outside-diff-project");
    const project = await bootstrapActiveProject(page, request, root, e2eUniqueLabel("Outside edit link"));
    await waitForChatComposerReady(page);
    const sessionId = await settledChatSessionId(page);
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
    try {
      const prompt = await apiPostPrompt(request, sessionId, { text: "Update the report." });
      expect(prompt.ok(), await prompt.text()).toBe(true);
      const driver = manualHarnessTools(request, sessionId);
      await driver.loadTools("command");
      const quoted = "'" + destination.replaceAll("'", "'\\''") + "'";
      const readCall = await driver.invoke("command", { command: `cat ${quoted}` });
      const checkpoints = `/v1/sessions/${sessionId}/checkpoints`;
      const settleOutsideCommand = async (callId: string, requiredReason: "outside_roots_read" | "outside_roots_write") => {
        const approved = new Set<string>();
        await expect.poll(async () => {
          const transcript = await apiJson<SessionTranscriptPage>(request, "GET", `/v1/sessions/${sessionId}/messages`);
          if (transcript.messages.some((message) => message.tool_result?.tool_call_id === callId)) return true;
          const response = await apiJson<CheckpointListResponse>(request, "GET", `${checkpoints}?kind=tool_approval`);
          for (const approval of response.checkpoints) {
            const plan = approval.tool_approval?.plan;
            const optionId = plan?.recommended_option_id;
            if (
              approval.status !== "pending" ||
              approved.has(approval.id) ||
              approval.tool_approval?.tool_call_id !== callId ||
              !plan?.reasons.includes(requiredReason) ||
              !optionId
            ) continue;
            await apiJson(request, "POST", `${checkpoints}/${approval.id}`, {
              kind: "tool_approval", action: "approve", option_id: optionId,
            });
            approved.add(approval.id);
          }
          return false;
        }, { timeout: 30_000 }).toBe(true);
        await driver.completed(callId);
      };
      await settleOutsideCommand(readCall, "outside_roots_read");
      const call = await driver.invoke("command", {
        command: `edit --path ${quoted} --old-string 'Original report' --new-string 'Updated report'`,
      });
      await settleOutsideCommand(call, "outside_roots_write");
      expect(readFileSync(destination, "utf8")).toBe("Updated report\n");
      const transcript = await apiJson<SessionTranscriptPage>(request, "GET", `/v1/sessions/${sessionId}/messages`);
      const message = transcript.messages.find((entry) => entry.tool_result?.tool_call_id === call);
      expect(message?.tool_result?.file_edit_previews).toContainEqual(expect.objectContaining({ path: destination }));
      expect(message?.source_context?.locations).toContainEqual(expect.objectContaining({
        project_id: project.id, path: destination.slice(1), file_id: expect.any(String),
      }));
    } finally {
      await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "The report is updated." });
    }

    const group = liveChatStage(page).getByTestId("diff-group");
    await group.getByTestId("diff-group-files").click();
    const card = group.getByTestId("file-edit-diff").filter({ hasText: destination });
    const disclosure = card.getByTestId("file-edit-diff-toggle");
    await expect(disclosure).toHaveAttribute("aria-expanded", "true");
    await disclosure.click();
    await expect(disclosure).toHaveAttribute("aria-expanded", "false");
    await disclosure.click();
    await expect(disclosure).toHaveAttribute("aria-expanded", "true");
    const link = card.getByTestId("source-path-link");
    await expect(link).toBeVisible();
    const open = page.waitForResponse((response) => {
      const request = response.request();
      return new URL(response.url()).pathname === `/v1/projects/${project.id}/editor-documents` &&
        request.method() === "POST" && Boolean(request.postDataJSON().file_id);
    });
    await link.click();
    expect((await open).ok()).toBe(true);
    const editor = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
    await expect(editor).toContainText("Updated report");
  } finally {
    rmSync(folder, { recursive: true, force: true });
  }
});

webE2e("A location keeps its name readable in the narrowest tree", async ({ page, request }) => {
  const folder = e2eTempDir(request, "outside-narrow-location-with-a-long-name");
  const outside = path.join(folder, "narrow.txt");
  const root = e2eTempDir(request, "outside-narrow-project");
  writeFileSync(outside, "Narrow\n");
  writeFileSync(path.join(root, "project.txt"), "Project notes\n");
  const project = await bootstrapActiveProject(page, request, root, e2eUniqueLabel("Narrow outside location"));
  await sendChatPrompt(page, "Keep this file handy.");
  await expect(liveChatStage(page).getByText("Harness reply.", { exact: true })).toBeVisible();
  const picked = await apiJson<OpenedOutsideFile>(request, "POST", `/v1/projects/${project.id}/source/outside-files`, {
    session_id: await settledChatSessionId(page),
    path: outside,
  });
  await page.getByTestId("project-files-entry").click();
  const tree = page.getByTestId("files-tree");
  const section = tree.getByTestId("files-tree-outside-section");
  const location = tree.locator(`[data-testid="files-tree-dir"][data-root="${picked.location.id}"]`);
  await expect(section).toBeVisible();
  await expect(location).toBeVisible();

  const grip = page.getByTestId("files-tree-resize");
  await grip.focus();
  const minimum = Number(await grip.getAttribute("aria-valuemin"));
  for (let step = 0; step < 60 && Number(await grip.getAttribute("aria-valuenow")) > minimum; step++) {
    await page.keyboard.press("ArrowLeft");
  }
  await expect(grip).toHaveAttribute("aria-valuenow", String(minimum));

  const sectionBox = await section.boundingBox();
  const locationBox = await location.boundingBox();
  expect(sectionBox && locationBox && sectionBox.y < locationBox.y).toBe(true);
  const name = location.locator(".den-files-tree__name");
  const tag = location.locator(".den-files-tree__outside-tag");
  await expect(name).toHaveText(picked.location.label);
  const nameBox = await name.boundingBox();
  const tagBox = await tag.boundingBox();
  expect(nameBox?.width ?? 0).toBeGreaterThanOrEqual(36);
  expect(tagBox && locationBox && tagBox.x + tagBox.width <= locationBox.x + locationBox.width + 0.5).toBe(true);
});
