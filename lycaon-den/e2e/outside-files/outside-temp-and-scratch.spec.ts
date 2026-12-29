import { existsSync, mkdtempSync, readFileSync, realpathSync, rmSync } from "node:fs";
import { homedir } from "node:os";
import path from "node:path";
import { expect, type APIRequestContext } from "@playwright/test";
import type { SessionTranscriptPage, SourceWalkResponse } from "../../src/api/types.ts";
import {
  apiJson, apiPostPrompt, bootstrapActiveProject, e2eTempDir, e2eUniqueLabel,
  liveChatStage, settledChatSessionId, waitForChatComposerReady, webE2e,
} from "../helpers.ts";
import { settleOutsideCommand } from "./settle-outside-command.ts";
import { manualHarnessTools } from "../manual-harness-tools.ts";

function quotePath(value: string): string {
  return "'" + value.replaceAll("'", "'\\''") + "'";
}

async function manualSession(page: Parameters<typeof bootstrapActiveProject>[0], request: APIRequestContext, label: string, prompt: string) {
  const root = e2eTempDir(request, `${label}-project`);
  const project = await bootstrapActiveProject(page, request, root, e2eUniqueLabel(label));
  await waitForChatComposerReady(page);
  const sessionId = await settledChatSessionId(page);
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  const sent = await apiPostPrompt(request, sessionId, { text: prompt });
  expect(sent.ok(), await sent.text()).toBe(true);
  const driver = manualHarnessTools(request, sessionId);
  await driver.loadTools("command");
  return { project, sessionId, driver };
}

webE2e("home and shared temp redirects reach Files and Review", async ({ page, request }) => {
  const folder = realpathSync(process.env.LYCAON_E2E_DOCKER_STACK === "1"
    ? e2eTempDir(request, "redirect-home")
    : mkdtempSync(path.join(process.env.PW_TEST_HOST_HOME ?? homedir(), "pw-e2e-outside-")));
  const home = path.join(folder, "a.txt");
  const shared = path.join(realpathSync("/tmp"), `pw-e2e-${path.basename(folder)}.txt`);
  let expectedHomeFileId = "";
  try {
    const { project, sessionId, driver } = await manualSession(page, request, "Bug bash redirects", "Create a test file in my home dir, then one in /tmp.");
    try {
      const write = await driver.invoke("command", {
        command: `printf 'first\\n' > ${quotePath(home)} && cat -n ${quotePath(home)}`,
        capability_request: { write_root: home },
      });
      const written = await settleOutsideCommand(request, sessionId, write);
      expect(readFileSync(home, "utf8")).toBe("first\n");
      expect(written.content).toContain("first");
      const temp = await driver.invoke("command", {
        command: `printf 'second\\n' > ${quotePath(shared)} && cat ${quotePath(shared)}`,
      });
      const tempWritten = await settleOutsideCommand(request, sessionId, temp);
      expect(tempWritten.content).toContain("second");
      if (process.env.LYCAON_E2E_DOCKER_STACK !== "1") {
        expect(readFileSync(shared, "utf8")).toBe("second\n");
      }
      await settleOutsideCommand(request, sessionId, await driver.invoke("command", { command: `rm ${quotePath(shared)}` }));
      const afterRm = await settleOutsideCommand(request, sessionId, await driver.invoke("command", {
        command: `cat ${quotePath(shared)}`,
      }));
      expect(afterRm.content).toContain("No such file or directory");
      if (process.env.LYCAON_E2E_DOCKER_STACK !== "1") {
        expect(existsSync(shared)).toBe(false);
      }
      const transcript = await apiJson<SessionTranscriptPage>(request, "GET", `/v1/sessions/${sessionId}/messages`);
      const homeLocation = transcript.messages
        .find((message) => message.tool_result?.tool_call_id === write)
        ?.source_context?.locations?.find((loc) => loc.path === home.slice(1));
      expect(homeLocation?.file_id).toBeTruthy();
      expectedHomeFileId = homeLocation!.file_id!;
    } finally {
      await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Both files are done." });
    }

    const review = await apiJson<SourceWalkResponse>(request, "GET",
      `/v1/projects/${project.id}/source/walk?baseline=${encodeURIComponent(`session:${sessionId}`)}&limit=100`);
    const paths = review.files.map((entry) => entry.path);
    expect(paths).toContain(home.slice(1));
    expect(paths).toContain(shared.slice(1));

    const group = liveChatStage(page).getByTestId("diff-group").first();
    await group.getByTestId("diff-group-files").click();
    const card = group.getByTestId("file-edit-diff").filter({ hasText: home }).first();
    const disclosure = card.getByTestId("file-edit-diff-toggle");
    if (await disclosure.getAttribute("aria-expanded") !== "true") await disclosure.click();
    const opened = page.waitForResponse((response) => new URL(response.url()).pathname === `/v1/projects/${project.id}/editor-documents` &&
      response.request().method() === "POST");
    await card.getByTestId("source-path-link").click();
    const openedResponse = await opened;
    expect(openedResponse.ok()).toBe(true);
    const reqBody = openedResponse.request().postDataJSON() as { file_id?: string; path?: string };
    expect(reqBody.file_id).toBe(expectedHomeFileId);
    const resBody = (await openedResponse.json()) as { file_id?: string; path?: string };
    expect(resBody.file_id).toBe(expectedHomeFileId);
    expect(resBody.path).toBe(home.slice(1));
    await expect(page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content")).toContainText("first");

    const tree = page.getByTestId("files-tree");
    await expect(tree.getByTestId("files-tree-outside-section")).toHaveText("Outside project");
    await expect(tree.getByTestId("files-tree-dir").filter({ hasText: path.basename(folder) })).toBeVisible();
  } finally {
    rmSync(folder, { recursive: true, force: true });
    rmSync(shared, { force: true });
  }
});

webE2e("@scratch work is one editable location without program temp", async ({ page, request }) => {
  const { sessionId, driver } = await manualSession(page, request, "Bug bash scratch", "Draft a note in scratch.");
  let draft = "";
  try {
    const write = await driver.invoke("command", {
      command: "printf 'draft\\n' > \"$scratch\"/draft.md && external -- sh -c 'for i in 1 2 3; do : > \"$TMPDIR/junk$i\"; done'",
    });
    await settleOutsideCommand(request, sessionId, write);
    const transcript = await apiJson<SessionTranscriptPage>(request, "GET", `/v1/sessions/${sessionId}/messages`);
    const location = transcript.messages.find((message) => message.tool_result?.tool_call_id === write)?.source_context?.locations
      ?.find((entry) => entry.path.endsWith("/draft.md"));
    expect(location?.file_id).toBeTruthy();
    draft = `/${location!.path}`;
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Drafted." });
  }

  await page.getByTestId("project-files-entry").click();
  const tree = page.getByTestId("files-tree");
  await expect(tree.getByTestId("files-tree-outside-section")).toBeVisible();
  const scratch = tree.getByTestId("files-tree-dir").filter({ hasText: "@scratch" });
  await expect(scratch).toBeVisible();
  const toggle = scratch.getByTestId("files-tree-dir-toggle");
  if (await toggle.getAttribute("aria-expanded") !== "true") await toggle.click();
  const file = tree.getByTestId("files-tree-file").filter({ hasText: "draft.md" });
  await expect(file).toBeVisible();
  // Inspect the actual directory and file lists so any leaked temp directory or junk file fails regardless of name.
  const outsideDirs = (await tree.getByTestId("files-tree-dir").allTextContents()).map((s) => s.trim());
  expect(outsideDirs).toEqual(["@scratch"]);
  const visibleFiles = (await tree.getByTestId("files-tree-file").allTextContents()).map((s) => s.trim());
  expect(visibleFiles).toEqual(["draft.md"]);

  await file.dblclick();
  const content = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  await expect(content).toBeEditable({ timeout: 15_000 });
  await expect(content).toContainText("draft");
  await content.locator(".cm-line").first().click({ clickCount: 3 });
  await expect(content).toBeFocused();
  await page.keyboard.press("Backspace");
  await expect(content).not.toContainText("draft");
  await page.keyboard.insertText("edited draft");
  await expect(content).toHaveText("edited draft");
  await page.getByTestId("files-editor-save").click();
  await expect.poll(() => readFileSync(draft, "utf8")).toBe("edited draft");
});
