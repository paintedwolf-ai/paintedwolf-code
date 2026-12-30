import { expect } from "@playwright/test";
import { writeFileSync } from "node:fs";
import path from "node:path";
import { liveChatStage, openProjectFilesFixture, settledChatSessionId, webE2e } from "./helpers.ts";

const EXAMPLE_SOURCE = [
  "const first = 1;",
  "const second = 2;",
  "const third = 3;",
  "const fourth = 4;",
  "const fifth = 5;",
  "",
].join("\n");

type PromptBody = {
  mode?: string;
  references?: Array<{
    kind?: string;
    path?: string;
    project_id?: string;
    root_id?: string;
    start_line?: number;
    end_line?: number;
  }>;
};

webE2e.describe("add to a new chat in split view", () => {
  for (const collapsed of [false, true]) {
    webE2e(`preserves selected line bounds in a new split chat with the conversation ${collapsed ? "hidden" : "visible"}`, async ({ page, request }) => {
      await page.setViewportSize({ width: 1500, height: 900 });
      const { project } = await openProjectFilesFixture(page, request, {
        prefix: "new-chat-selection", name: "New chat selection",
        seed: (root) => writeFileSync(path.join(root, "example.ts"), EXAMPLE_SOURCE),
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
      const lines = editor.locator(".cm-line");
      await expect(lines).toHaveCount(6);
      // Select interior lines 2..4, then right-click inside the active selection on line 3.
      await lines.nth(1).click();
      await editor.press("Shift+ArrowDown");
      await editor.press("Shift+ArrowDown");
      await lines.nth(2).click({ button: "right" });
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
      const posted = page.waitForRequest((req) =>
        req.method() === "POST" && new URL(req.url()).pathname === `/v1/sessions/${newSession}/prompts`,
      );
      await stage.getByTestId("composer-send").click();
      const body = (await posted).postDataJSON() as PromptBody;
      expect(body.mode).toBe("ask");
      expect(body.references).toEqual([
        {
          kind: "path-file",
          path: "example.ts",
          project_id: project.id,
          root_id: project.roots[0]!.id,
          start_line: 2,
          end_line: 4,
        },
      ]);
    });
  }

  webE2e("sends a whole-file reference without line bounds when selection is empty", async ({ page, request }) => {
    await page.setViewportSize({ width: 1500, height: 900 });
    const { project } = await openProjectFilesFixture(page, request, {
      prefix: "new-chat-empty-selection", name: "New chat empty selection",
      seed: (root) => writeFileSync(path.join(root, "example.ts"), EXAMPLE_SOURCE),
    });
    await page.getByTestId("layout-dock-btn").click();
    await page.getByTestId("layout-tile-split").click();
    await page.getByTestId("layout-dock-btn").click();
    await expect(page.getByTestId("split-divider")).toBeVisible();
    const previousSession = await settledChatSessionId(page);

    await page.getByTestId("files-tree-file").filter({ hasText: "example.ts" }).click();
    const editor = page.getByTestId("files-editor-host").locator(".cm-content").filter({ visible: true });
    await expect(editor).toHaveAttribute("contenteditable", "true");
    const lines = editor.locator(".cm-line");
    await expect(lines).toHaveCount(6);
    // Single click leaves an empty caret on line 3 with no selected range.
    await lines.nth(2).click();
    await lines.nth(2).click({ button: "right" });
    await page.getByRole("menuitem", { name: /^Add to chat/ }).click();
    await page.getByTestId("chat-destination-new").click();

    await expect(page.getByTestId("chat-destination-picker")).toBeHidden();
    await expect.poll(() => settledChatSessionId(page)).not.toBe(previousSession);
    const stage = liveChatStage(page);
    const attachment = stage.getByTestId("composer-attachment-chip");
    await expect(attachment).toContainText("example.ts");
    await stage.getByRole("radio", { name: "Ask" }).click();

    const newSession = await settledChatSessionId(page);
    expect(newSession).toBeTruthy();
    expect(newSession).not.toBe(previousSession);
    const posted = page.waitForRequest((req) =>
      req.method() === "POST" && new URL(req.url()).pathname === `/v1/sessions/${newSession}/prompts`,
    );
    await stage.getByTestId("composer-send").click();
    const body = (await posted).postDataJSON() as PromptBody;
    expect(body.mode).toBe("ask");
    expect(body.references).toEqual([
      {
        kind: "path-file",
        path: "example.ts",
        project_id: project.id,
        root_id: project.roots[0]!.id,
      },
    ]);
  });
});
