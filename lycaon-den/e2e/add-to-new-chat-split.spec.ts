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
});
