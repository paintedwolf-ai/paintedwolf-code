import { runFixtureGit } from "./fixtures/git-fixture.ts";
import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { expect, type APIRequestContext } from "@playwright/test";
import { apiConfig, apiJson, apiPostPrompt, modelIndependentWebE2e, openProjectFilesFixture, webE2e } from "./helpers.ts";
import { manualHarnessTools } from "./manual-harness-tools.ts";

// The tool result may prefix its JSON payload with display text.
function programResult(content: string): { status: number; stdout: string; stderr: string } {
  return JSON.parse(content.slice(content.indexOf("{")));
}

// An open editor document can briefly hold the per-path lock while syncing an update;
// retry only the host's retryable source_path_busy refusal with the same operation_id
// (prepareExecution resets sourceMutationFailed rows for idempotent retry) and fail
// immediately on any other error.
async function writeSourceWithBusyRetry(
  request: APIRequestContext,
  url: string,
  headers: Record<string, string>,
  payload: { root_id: string; path: string; content: string; base_sha256: string },
): Promise<string> {
  const operationId = crypto.randomUUID();
  let sha256 = "";
  await expect
    .poll(async () => {
      const result = await request.put(url, {
        headers,
        params: { checkout_target: "project" },
        data: { operation_id: operationId, ...payload, encoding: "utf-8" },
      });
      if (result.ok()) {
        sha256 = (await result.json()).sha256 as string;
        return "ok";
      }
      const raw = await result.text();
      let refusal: { code?: string; retryable?: boolean } | null = null;
      try {
        refusal = JSON.parse(raw) as { code?: string; retryable?: boolean };
      } catch {
        refusal = null;
      }
      if (refusal?.code !== "source_path_busy" || refusal.retryable !== true) {
        throw new Error(`source write failed (${result.status()}): ${raw}`);
      }
      return "busy";
    })
    .toBe("ok");
  return sha256;
}

modelIndependentWebE2e("source writes refresh clean editors and preserve unsaved typing", async ({ page, request }) => {
  const { project, root } = await openProjectFilesFixture(page, request, {
    prefix: "editor-source-refresh", name: "Editor source refresh",
    seed: (root) => writeFileSync(path.join(root, "sample.txt"), "initial text\n"),
  });
  await page.getByTestId("files-tree-file").filter({ hasText: "sample.txt" }).click();
  const host = page.getByTestId("files-editor-host").filter({ visible: true });
  const content = host.locator(".cm-content");
  await expect(content).toContainText("initial text");
  await expect(content).toHaveAttribute("contenteditable", "true");
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  const rootId = project.roots[0]!.id;
  const response = await request.get(`${apiUrl}/v1/projects/${project.id}/source?path=sample.txt&root_id=${rootId}`, { headers });
  expect(response.ok()).toBe(true);
  let sha = (await response.json()).sha256 as string;
  const write = async (text: string) => {
    sha = await writeSourceWithBusyRetry(request, `${apiUrl}/v1/projects/${project.id}/source`, headers, {
      root_id: rootId, path: "sample.txt", content: text, base_sha256: sha,
    });
  };
  await write("updated by a source action\n");
  await expect(content).toContainText("updated by a source action", { timeout: 15_000 });
  await content.click();
  await page.keyboard.press("ControlOrMeta+A");
  await page.keyboard.insertText("unsaved local work\n");
  await expect(page.getByTestId("files-editor-save")).toBeVisible();
  await write("another disk update\n");
  await expect.poll(async () => {
    const text = (await content.textContent()) ?? "";
    return {
      hasLocal: text.includes("unsaved local work"),
      hasRemote: text.includes("another disk update"),
    };
  }, { timeout: 15_000 }).toEqual({ hasLocal: true, hasRemote: true });
  await expect(page.getByTestId("files-editor-save")).toBeEnabled();
  await page.getByTestId("files-editor-save").click();
  await expect.poll(() => {
    const saved = readFileSync(path.join(root, "sample.txt"), "utf8");
    return {
      hasLocal: saved.includes("unsaved local work"),
      hasRemote: saved.includes("another disk update"),
    };
  }, { timeout: 15_000 }).toEqual({ hasLocal: true, hasRemote: true });
});

modelIndependentWebE2e("outside write immediately after a host write reaches the open editor", async ({ page, request }) => {
  const { project, root } = await openProjectFilesFixture(page, request, {
    prefix: "editor-immediate-outside", name: "Immediate outside edit",
    seed: (root) => writeFileSync(path.join(root, "sample.txt"), "initial text\n"),
  });
  await page.getByTestId("files-tree-file").filter({ hasText: "sample.txt" }).click();
  const content = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  await expect(content).toContainText("initial text");
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  const rootId = project.roots[0]!.id;
  const read = await request.get(`${apiUrl}/v1/projects/${project.id}/source?path=sample.txt&root_id=${rootId}`, { headers });
  expect(read.ok()).toBe(true);
  const before = await read.json();
  await writeSourceWithBusyRetry(request, `${apiUrl}/v1/projects/${project.id}/source`, headers, {
    root_id: rootId, path: "sample.txt", content: "host text\n", base_sha256: before.sha256,
  });
  writeFileSync(path.join(root, "sample.txt"), "outside edit immediately after save\n");
  await expect(content).toContainText("outside edit immediately after save", { timeout: 15_000 });
});

webE2e("a process the agent launches reads the person's unsaved text", async ({ page, request }) => {
  const { project, root } = await openProjectFilesFixture(page, request, {
    prefix: "editor-launch", name: "Editor agent launch",
    seed: (root) => {
      writeFileSync(path.join(root, "shared.txt"), "First line\nLast line\n");
      const git = (...args: string[]) => runFixtureGit(root, args);
      git("init", "--quiet");
      git("add", "shared.txt");
      git("commit", "--quiet", "--message", "Seed");
    },
  });
  const onDisk = () => readFileSync(path.join(root, "shared.txt"), "utf8");
  const sessionRow = page.locator('[data-testid="focused-session-list"] [data-session-id]');
  await expect(sessionRow).toHaveCount(1);
  const sessionId = (await sessionRow.getAttribute("data-session-id"))!;
  expect(sessionId).toBeTruthy();
  await page.getByTestId("files-tree-file").filter({ hasText: "shared.txt" }).click();
  const editor = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  await expect(editor).toBeEditable({ timeout: 15_000 });
  const typeAndConfirm = async (position: "Home" | "End", text: string) => {
    await editor.click();
    await page.keyboard.press(`ControlOrMeta+${position}`);
    const accepted = page.waitForResponse((response) => {
      const path = new URL(response.url()).pathname;
      return path.startsWith(`/v1/projects/${project.id}/editor-documents/`)
        && path.endsWith("/updates") && response.request().method() === "POST" && response.ok();
    });
    await page.keyboard.insertText(text);
    await accepted;
  };
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    const prompt = await apiPostPrompt(request, sessionId, { text: "Report what changed in shared.txt." });
    expect(prompt.ok(), await prompt.text()).toBe(true);
    const driver = manualHarnessTools(request, sessionId);
    await driver.loadTools("update_progress");
    await driver.completed(await driver.invoke("update_progress", {
      replace: [{ label: "Report what changed in shared.txt" }],
    }));
    const run = async (command: string) => {
      const content = await driver.completed(await driver.invoke("command", { command }));
      const result = programResult(content);
      expect(result.status, content).toBe(0);
      return { content, ...result };
    };
    expect((await run("git ls-files")).stdout).toContain("shared.txt");

    await typeAndConfirm("Home", "Unsaved person 🐺\n");

    expect((await run("cat shared.txt")).stdout).toContain("Unsaved person 🐺");
    expect(onDisk()).toBe("First line\nLast line\n");

    const diff = await run("git diff -- shared.txt");
    expect(diff.stdout, diff.content).toContain("+Unsaved person 🐺");
    expect(diff.content).not.toContain("unsaved_documents");
    expect(onDisk()).toBe("Unsaved person 🐺\nFirst line\nLast line\n");
    await expect(editor).toContainText("Unsaved person 🐺");
    await expect(page.getByTestId("files-editor-save")).toHaveCount(0);

    await typeAndConfirm("End", "Typed after the launch 世界\n");
    expect(onDisk()).not.toContain("Typed after the launch");
    expect((await run("git diff -- shared.txt")).stdout).toContain("+Typed after the launch 世界");
    expect(onDisk()).toBe("Unsaved person 🐺\nFirst line\nLast line\nTyped after the launch 世界\n");
    await expect(editor).toContainText("Typed after the launch 世界");
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Launch verification complete." });
    const pending = await apiJson<{ pending: boolean; id: string }>(request, "GET", "/harness/llm/pending");
    if (pending.pending) await apiJson(request, "POST", "/harness/llm/respond", { id: pending.id, content: "Launch verification complete." });
  }
});
