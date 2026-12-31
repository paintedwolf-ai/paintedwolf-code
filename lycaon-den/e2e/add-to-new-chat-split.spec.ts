import { expect } from "@playwright/test";
import { writeFileSync } from "node:fs";
import path from "node:path";
import { liveChatStage, openProjectFilesFixture, settledChatSessionId, webE2e } from "./helpers.ts";

webE2e.describe("add to a new chat in split view", () => {
  for (const collapsed of [false, true]) {
    webE2e(`opens the new destination with the conversation ${collapsed ? "hidden" : "visible"}`, async ({ page, request }) => {
      await page.setViewportSize({ width: 1500, height: 900 });
      const { project } = await openProjectFilesFixture(page, request, {
        prefix: "new-chat-selection", name: "New chat selection",
        seed: (root) => writeFileSync(path.join(root, "example.ts"), "const value = 1;\n"),
      });
      await page.getByTestId("layout-dock-btn").click();
      await page.getByTestId("layout-tile-split").click();
      await page.getByTestId("layout-dock-btn").click();
      await expect(page.getByTestId("split-divider")).toBeVisible();
      const previousSession = await settledChatSessionId(page);
      if (collapsed) {
        await page.getByTestId("conversation-collapse-btn").click();
        await expect(page.getByTestId("split-col-chat")).toBeHidden();
      }

      await page.getByTestId("files-tree-file").filter({ hasText: "example.ts" }).click();
      const editor = page.getByTestId("files-editor-host").locator(".cm-content").filter({ visible: true });
      await expect(editor).toHaveAttribute("contenteditable", "true");
      await editor.press("ControlOrMeta+a");
      await editor.click({ button: "right" });
      await page.getByRole("menuitem", { name: /^Add to chat/ }).click();
      await page.getByTestId("chat-destination-new").click();

      await expect(page.getByTestId("chat-destination-picker")).toBeHidden();
      await expect.poll(() => settledChatSessionId(page)).not.toBe(previousSession);
      await expect(page.getByTestId("split-col-chat")).toBeVisible();
      await expect(page.getByTestId("split-divider")).toBeVisible();
      await expect(editor).toBeVisible();
      const stage = liveChatStage(page);
      const attachment = stage.getByTestId("composer-attachment-chip");
      await expect(attachment).toContainText("example.ts");
      await stage.getByRole("radio", { name: "Ask" }).click();
      await expect(attachment).toContainText("example.ts");

      const newSession = await settledChatSessionId(page);
      expect(newSession).toBeTruthy();
      expect(newSession).not.toBe(previousSession);
      const posted = page.waitForRequest((request) =>
        request.method() === "POST" && new URL(request.url()).pathname === `/v1/sessions/${newSession}/prompts`,
      );
      await stage.getByTestId("composer-send").click();
      const body = (await posted).postDataJSON() as {
        mode?: string;
        references?: Array<{ kind?: string; path?: string; project_id?: string; root_id?: string }>;
      };
      expect(body.mode).toBe("ask");
      // Whole-file selection produces a file-level path-file reference (project_id/root_id/path, no line range).
      expect(body.references).toEqual([
        expect.objectContaining({
          kind: "path-file",
          path: "example.ts",
          project_id: project.id,
          root_id: project.roots[0]!.id,
        }),
      ]);
    });
  }

  webE2e("preserves selected line range across new chat split vs empty selection", async ({ page, request }) => {
    await page.setViewportSize({ width: 1500, height: 900 });
    const { project } = await openProjectFilesFixture(page, request, {
      prefix: "new-chat-lines", name: "New chat lines",
      seed: (root) => writeFileSync(
        path.join(root, "lines.ts"),
        "export const line1 = 1;\nexport const line2 = 2;\nexport const line3 = 3;\nexport const line4 = 4;\nexport const line5 = 5;\n",
      ),
    });
    await page.getByTestId("layout-dock-btn").click();
    await page.getByTestId("layout-tile-split").click();
    await page.getByTestId("layout-dock-btn").click();
    await expect(page.getByTestId("split-divider")).toBeVisible();

    await page.getByTestId("files-tree-file").filter({ hasText: "lines.ts" }).click();
    const editor = page.getByTestId("files-editor-host").locator(".cm-content").filter({ visible: true });
    await expect(editor).toHaveAttribute("contenteditable", "true");
    await expect(editor).toContainText("line4");

    // Select lines 2 through 4 explicitly via CodeMirror selection and send to a new chat.
    const previousSession = await settledChatSessionId(page);
    await editor.evaluate((el) => {
      type CmView = {
        state: { doc: { line(n: number): { from: number; to: number } } };
        dispatch(tr: { selection: { anchor: number; head: number } }): void;
      };
      const node = el as unknown as { cmTile?: { root?: { view?: CmView } }; cmView?: { view?: CmView } };
      const view = node.cmTile?.root?.view ?? node.cmView?.view;
      if (!view) throw new Error("CodeMirror view unavailable");
      view.dispatch({ selection: { anchor: view.state.doc.line(2).from, head: view.state.doc.line(4).to } });
    });
    await editor.click({ button: "right" });
    await page.getByRole("menuitem", { name: /^Add to chat/ }).click();
    await page.getByTestId("chat-destination-new").click();

    await expect.poll(() => settledChatSessionId(page)).not.toBe(previousSession);
    const stage = liveChatStage(page);
    const lineChip = stage.getByTestId("composer-attachment-chip");
    await expect(lineChip).toContainText("lines.ts");
    await expect(lineChip).toContainText("2");
    await expect(lineChip).toContainText("4");

    const rangeSession = await settledChatSessionId(page);
    const rangePosted = page.waitForRequest((req) =>
      req.method() === "POST" && new URL(req.url()).pathname === `/v1/sessions/${rangeSession}/prompts`,
    );
    await stage.getByTestId("composer-send").click();
    const rangeBody = (await rangePosted).postDataJSON() as {
      references?: Array<{ kind?: string; path?: string; start_line?: number; end_line?: number; project_id?: string; root_id?: string }>;
    };
    expect(rangeBody.references).toEqual([
      expect.objectContaining({
        path: "lines.ts",
        start_line: 2,
        end_line: 4,
        project_id: project.id,
        root_id: project.roots[0]!.id,
      }),
    ]);

    // Contrast: collapse to an empty selection and add to a new chat; reference carries no line range.
    await editor.evaluate((el) => {
      type CmView = {
        state: { doc: { line(n: number): { from: number } } };
        dispatch(tr: { selection: { anchor: number; head: number } }): void;
      };
      const node = el as unknown as { cmTile?: { root?: { view?: CmView } }; cmView?: { view?: CmView } };
      const view = node.cmTile?.root?.view ?? node.cmView?.view;
      if (!view) throw new Error("CodeMirror view unavailable");
      const pos = view.state.doc.line(3).from;
      view.dispatch({ selection: { anchor: pos, head: pos } });
    });
    await editor.click({ button: "right" });
    await page.getByRole("menuitem", { name: /^Add to chat/ }).click();
    await page.getByTestId("chat-destination-new").click();

    await expect.poll(() => settledChatSessionId(page)).not.toBe(rangeSession);
    const emptySession = await settledChatSessionId(page);
    await expect(stage.getByTestId("composer-attachment-chip")).toContainText("lines.ts");
    const emptyPosted = page.waitForRequest((req) =>
      req.method() === "POST" && new URL(req.url()).pathname === `/v1/sessions/${emptySession}/prompts`,
    );
    await stage.getByTestId("composer-send").click();
    const emptyBody = (await emptyPosted).postDataJSON() as {
      references?: Array<{ kind?: string; path?: string; start_line?: number; end_line?: number }>;
    };
    expect(emptyBody.references).toEqual([
      expect.objectContaining({ kind: "path-file", path: "lines.ts" }),
    ]);
    expect(emptyBody.references?.[0]?.start_line).toBeUndefined();
    expect(emptyBody.references?.[0]?.end_line).toBeUndefined();
  });
});
