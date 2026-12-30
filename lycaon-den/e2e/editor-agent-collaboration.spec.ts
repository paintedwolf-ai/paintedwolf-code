import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { expect, type Locator } from "@playwright/test";
import * as Y from "yjs";
import type { EditorDocument } from "../src/api/types.ts";
import { apiJson, apiPostPrompt, openProjectFilesFixture, webE2e } from "./helpers.ts";
import { manualHarnessTools, shellWord } from "./manual-harness-tools.ts";

async function typeAtBoundary(editor: Locator, boundary: "Home" | "End", text: string) {
  await expect(editor).toBeEditable();
  await editor.press(`ControlOrMeta+${boundary}`);
  await expect(editor).toBeFocused();
  await editor.page().keyboard.insertText(text + "\n");
  await expect(editor).toContainText(text);
}

/** The accepted text a wire document carries inside its CRDT state. */
function documentText(document: EditorDocument): string {
  const state = new Y.Doc();
  Y.applyUpdate(state, new Uint8Array(Buffer.from(document.crdt_update, "base64")));
  const text = state.getText("text").toString();
  state.destroy();
  return text;
}

webE2e("agent commands read the person's unsaved text and edit it while they keep typing", async ({ page, request }) => {
  const { project, root } = await openProjectFilesFixture(page, request, {
    prefix: "editor-agent", name: "Editor agent collaboration",
    seed: (root) => writeFileSync(path.join(root, "shared.txt"), "First line\nAgent target\nLast line\n"),
  });
  const sessionRow = page.locator('[data-testid="focused-session-list"] [data-session-id]');
  await expect(sessionRow).toHaveCount(1);
  const sessionId = (await sessionRow.getAttribute("data-session-id"))!;
  expect(sessionId).toBeTruthy();
  await page.getByTestId("files-tree-file").filter({ hasText: "shared.txt" }).click();
  const editor = page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content");
  await expect(editor).toBeEditable({ timeout: 15_000 });
  await typeAtBoundary(editor, "Home", "Unsaved person 🐺");
  const documentUrl = `/v1/projects/${project.id}/editor-documents?checkout_target=project`;
  const readDocument = () => apiJson<EditorDocument>(request, "POST", documentUrl,
    { path: "shared.txt", root_id: project.roots[0]!.id, client_id: "fixture-observer" });
  await expect.poll(async () => documentText(await readDocument())).toContain("Unsaved person 🐺");
  expect(readFileSync(path.join(root, "shared.txt"), "utf8")).not.toContain("Unsaved person");
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    const prompt = await apiPostPrompt(request, sessionId, { text: "Read shared.txt and replace Agent target with Agent changed, preserving the person's edits." });
    expect(prompt.ok(), await prompt.text()).toBe(true);
    const driver = manualHarnessTools(request, sessionId);
    await driver.loadTools("update_progress");
    await driver.completed(await driver.invoke("update_progress", {
      replace: [
        { label: "Update shared.txt while preserving the person's edits" },
        { label: "Verify the shared document" },
      ],
    }));
    const read = await driver.completed(await driver.invoke("command", { command: "cat shared.txt" }));
    expect(read).toContain("Unsaved person 🐺");
    await typeAtBoundary(editor, "End", "Typed after agent read 世界");
    await expect.poll(async () => documentText(await readDocument())).toContain("Typed after agent read 世界");
    await driver.completed(await driver.invoke("command", {
      command: "edit --path shared.txt --old-string 'Agent target' --new-string 'Agent changed'",
    }));
    await expect(editor).toContainText("Agent changed", { timeout: 15_000 });
    await expect(editor).toContainText("Unsaved person 🐺");
    await expect(editor).toContainText("Typed after agent read 世界");
    await expect.poll(() => readFileSync(path.join(root, "shared.txt"), "utf8"))
      .toBe("Unsaved person 🐺\nFirst line\nAgent changed\nLast line\nTyped after agent read 世界\n");
    await driver.completed(await driver.invoke("command", { command: "cat shared.txt" }));
    const current = documentText(await readDocument());
    await driver.completed(await driver.invoke("command", {
      command: `printf '%s' ${shellWord(current.replace("Last line", "Whole-file writer"))} > shared.txt`,
    }));
    await expect(editor).toContainText("Whole-file writer");
    await expect(editor).toContainText("Unsaved person 🐺");
    await expect.poll(() => readFileSync(path.join(root, "shared.txt"), "utf8"))
      .toBe(current.replace("Last line", "Whole-file writer"));
    await typeAtBoundary(editor, "End", "Person after both agent changes");
    await page.getByRole("button", { name: "File version: Current", exact: true }).click();
    const menu = page.getByRole("menu");
    await menu.getByText("2 edits in the editor", { exact: true }).click();
    await expect(menu.getByRole("button", { name: /^Undo edit / })).toHaveCount(2);
    await menu.getByRole("button", { name: "Undo edit 2", exact: true }).click();
    await expect(editor).toContainText("Last line");
    await expect(editor).not.toContainText("Whole-file writer");
    await expect(editor).toContainText("Agent changed");
    await expect(editor).toContainText("Person after both agent changes");
    await expect(editor).toBeFocused();
    await page.keyboard.press("ControlOrMeta+z");
    await expect(editor).toContainText("Whole-file writer");
    await expect(editor).toContainText("Person after both agent changes");
    await editor.press("ControlOrMeta+Shift+z");
    await expect(editor).toContainText("Last line");
    await expect(editor).not.toContainText("Whole-file writer");
    await expect(editor).toContainText("Person after both agent changes");
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Collaboration verification complete." });
    const pending = await apiJson<{ pending: boolean; id: string }>(request, "GET", "/harness/llm/pending");
    if (pending.pending) await apiJson(request, "POST", "/harness/llm/respond", { id: pending.id, content: "Collaboration verification complete." });
  }
});
