import { randomUUID } from "node:crypto";
import { expect, type APIResponse } from "@playwright/test";
import {
  apiConfig, apiSeedSessionTranscript, bootstrapChatSession,
  modelIndependentWebE2e, settledChatSessionId, transcriptMessages,
} from "./helpers.ts";
import type { ProjectSourceReadResponse, SourceOperationStatus } from "../src/api/types.ts";

modelIndependentWebE2e.use({ browserName: "webkit" });

modelIndependentWebE2e("chat links open known deletions and follow recreated paths", async ({ page, request }, testInfo) => {
  const project = await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  const base = `${apiUrl}/v1/projects/${project.id}/source`;
  const rootId = project.roots[0]!.id;
  const path = `retained-${randomUUID()}.ts`;
  const unseenPath = `unseen-${randomUUID()}.ts`;
  const settled = async (response: APIResponse, operationId: string) => {
    expect(response.ok(), await response.text()).toBeTruthy();
    if (response.status() !== 202) return;
    const receipt = await response.json() as SourceOperationStatus;
    expect(receipt.operation_id).toBe(operationId);
    await expect.poll(async () => {
      const status = await request.get(`${base}/operations/${operationId}`, { headers });
      expect(status.ok(), await status.text()).toBeTruthy();
      const result = await status.json() as SourceOperationStatus;
      expect(result.operation_id).toBe(operationId);
      if (result.complete) expect(result.state, JSON.stringify(result.error)).toBe("completed");
      return result.complete;
    }).toBe(true);
  };
  const create = async (path: string, content: string) => {
    const createId = randomUUID();
    const created = await request.post(base, { headers, params: { checkout_target: "project" }, data: {
      operation_id: createId, root_id: rootId, path, kind: "file",
    } });
    await settled(created, createId);
    const read = await request.get(base, { headers, params: { root_id: rootId, path } });
    expect(read.ok(), await read.text()).toBeTruthy();
    const source = await read.json() as ProjectSourceReadResponse;
    const saveId = randomUUID();
    const saved = await request.put(base, { headers, params: { checkout_target: "project" }, data: {
      operation_id: saveId, root_id: rootId, path,
      encoding: source.encoding, base_sha256: source.sha256, content,
    } });
    await settled(saved, saveId);
  };
  await create(path, "// Retained before deletion\nexport const original = true;\n");
  await create(unseenPath, "// Existing file outside the agent's source context\n");
  const deleteId = randomUUID();
  const deleted = await request.delete(base, { headers, params: {
    checkout_target: "project", operation_id: deleteId, root_id: rootId, path,
  } });
  await settled(deleted, deleteId);
  const messageId = randomUUID();
  await apiSeedSessionTranscript(request, sessionId, transcriptMessages([{
    id: messageId, role: "assistant", content: `See \`${path}:2\`. The unrelated \`${unseenPath}\` stays plain.`,
    source_context: { locations: [{ project_id: project.id, root_id: rootId, path, entry_kind: "file" }], truncated: false },
    created_at: new Date().toISOString(), seq: 1, ord: 1,
  }]));
  const prose = page.locator(`[data-msg-id="${messageId}"] .assistant-prose`);
  const link = prose.getByRole("button", { name: `${path}:2`, exact: true });
  await expect(link).toBeVisible();
  await expect(prose.getByRole("button", { name: unseenPath, exact: true })).toHaveCount(0);
  // The link opens the deletion the host has retained.
  await expect.poll(async () => {
    const read = await request.get(base, { headers, params: { root_id: rootId, path, include_deleted: true } });
    return ((await read.json()) as ProjectSourceReadResponse).deleted?.previous?.availability;
  }).toBe("available");
  await link.click();
  // Cold Files navigation loads the lazy editor bundle and initial source walk before publishing ResidentSurface.
  await expect(page.getByTestId("project-files-view").filter({ visible: true })).toBeVisible({ timeout: 15_000 });
  const document = page.getByTestId("file-deletion-document").filter({ visible: true });
  await expect(document).toContainText("Retained before deletion");
  await expect(page.getByTestId("files-editor-restore-deleted").filter({ visible: true })).toBeVisible();
  // The retained contents read as the deletion they are, as on every other reader surface.
  await expect(document.locator(".cm-den-reader-delete")).toHaveCount(2);
  await expect(document.locator(".cm-content")).toHaveAttribute("contenteditable", "false");
  const tab = page.getByTestId("files-tab").filter({ hasText: path.replace(/\.ts$/, "") });
  await expect(tab.locator('.den-files-tab__name[data-file-change="deleted"]')).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath("deleted-chat-link.png") });

  await create(path, "// Replacement at the same path\nexport const replacement = true;\n");
  await page.locator(`[data-testid="focused-session-list"] [data-session-id="${sessionId}"]`).click();
  await expect(link).toBeVisible();
  await link.click();
  await expect(page.getByTestId("file-deletion-document").filter({ visible: true })).toHaveCount(0);
  await expect(page.locator('.project-files-view .cm-content[contenteditable="true"]').filter({ visible: true })).toContainText("Replacement at the same path");
  await expect(tab.locator('.den-files-tab__name[data-file-change="deleted"]')).toHaveCount(0);
});
