import { existsSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { expect, type Page } from "@playwright/test";
import { runFixtureGit } from "./fixtures/git-fixture.ts";
import { modelIndependentWebE2e, openProjectFilesFixture } from "./helpers.ts";

const GIT_IDENTITY = { name: "Files test", email: "files@example.test" };

function git(root: string, ...args: string[]) {
  runFixtureGit(root, args, { identity: GIT_IDENTITY });
}

async function appMod(page: Page): Promise<string> {
  return (await page.evaluate(() => "__TAURI_INTERNALS__" in window))
    ? "ControlOrMeta"
    : "Meta";
}

async function fileAction(page: Page, name: string, action: string) {
  const row = page.locator(`[data-files-ctx="tree-row"][data-name="${name}"]:not([data-testid="files-tree-sticky-dir"])`);
  await row.locator("button.den-files-tree__label").focus();
  await row.hover();
  await row.getByRole("button", { name: `More actions for ${name}`, exact: true }).click();
  await page.getByRole("menuitem", { name: action, exact: true }).click();
}

modelIndependentWebE2e("git project folder: rename open file, save, and reopen closed tab", async ({ page, request }) => {
  const original = "notes.md";
  const renamed = "renamed-notes.md";
  const savedContent = "# Updated after rename\n\nSaved in a real Git project.\n";

  const seeded = await openProjectFilesFixture(page, request, {
    prefix: "git-rename-reopen",
    name: "Git rename and reopen",
    seed: (root) => {
      git(root, "init", "-b", "main");
      writeFileSync(path.join(root, original), "# Initial\n");
      git(root, "add", "-A");
      git(root, "commit", "-m", "baseline");
    },
  });

  await page.getByTestId("files-tree-file").filter({ hasText: original }).click();
  await expect(page.locator(".den-files-editor__status:visible")).toHaveAttribute("data-editor-identity", "editing");

  await fileAction(page, original, "Rename");
  const renameInput = page.getByRole("textbox", { name: `Rename ${original}`, exact: true });
  await renameInput.fill(renamed);
  await renameInput.press("Enter");

  const crumb = page.getByTestId("files-editor-crumb");
  await expect(crumb.getByRole("button", { name: renamed, exact: true })).toHaveAttribute("data-path", renamed);
  await expect(page.getByTestId("files-tab").filter({ hasText: renamed })).toBeVisible();
  await expect.poll(() => existsSync(path.join(seeded.root, original))).toBe(false);

  const editor = page.getByTestId("files-editor-host").locator(".cm-content");
  await expect(editor).toBeEditable();
  await page.getByTestId("files-editor-host").locator(".cm-line").first().click({ clickCount: 3 });
  await page.keyboard.press("Backspace");
  await page.keyboard.press("Delete");
  await page.keyboard.insertText(savedContent);
  await page.getByTestId("files-editor-save").click();

  await expect.poll(() => existsSync(path.join(seeded.root, original))).toBe(false);
  await expect.poll(() => existsSync(path.join(seeded.root, renamed)) ? readFileSync(path.join(seeded.root, renamed), "utf8") : null).toBe(savedContent);

  await page.getByTestId("files-tab-close").click();
  await expect(page.getByTestId("files-tab")).toHaveCount(0);

  await page.keyboard.press(`${await appMod(page)}+Shift+T`);
  await expect(page.getByTestId("files-tab").filter({ hasText: renamed })).toBeVisible();
  await expect(crumb.getByRole("button", { name: renamed, exact: true })).toHaveAttribute("data-path", renamed);
  await expect(page.getByTestId("files-editor-host").filter({ visible: true })).toContainText("Saved in a real Git project.");
});
