import { runFixtureGit } from "./fixtures/git-fixture.ts";
import { existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import path from "node:path";
import {
  expect,
  type APIRequestContext,
  type BrowserContext,
  type Locator,
  type Page,
  type TestInfo,
} from "@playwright/test";
import {
  activateProject,
  apiAttachProjectRoot,
  apiCreateProjectWithRoot,
  apiJson,
  apiSeedSessionTranscript,
  e2eTempDir,
  e2eUniqueLabel,
  gotoShell,
  openBottomTab,
  openNewChatSession,
  openSessionRow,
  seedAppState,
  settledChatSessionId,
  transcriptMessages,
} from "./helpers.ts";

type GitWorktreeView = {
  bound: boolean;
  session_id: string;
  worktree_id?: string;
  branch?: string;
  base_branch?: string;
  state?: string;
};

const QUALIFICATION_IDENTITY = { name: "Qualification", email: "qual@example.test" };

function runGit(cwd: string, ...args: string[]): string {
  return runFixtureGit(cwd, args, { identity: QUALIFICATION_IDENTITY });
}

function worktreePathForBranch(toplevel: string, branch: string): string {
  const out = runGit(toplevel, "worktree", "list", "--porcelain");
  for (const block of out.split(/\n\n+/)) {
    const lines = block.split("\n").filter(Boolean);
    const wtLine = lines.find((l) => l.startsWith("worktree "));
    const brLine = lines.find((l) => l.startsWith("branch "));
    if (!wtLine || !brLine) continue;
    const ref = brLine.slice("branch ".length).trim();
    if (ref === `refs/heads/${branch}` || ref === branch) {
      return wtLine.slice("worktree ".length).trim();
    }
  }
  throw new Error(`missing worktree for branch ${branch}:\n${out}`);
}

async function dismissTips(page: Page) {
  for (let i = 0; i < 6; i += 1) {
    const dismiss = page.getByTestId("first-time-tip-dismiss");
    if (!(await dismiss.isVisible().catch(() => false))) return;
    await dismiss.click();
    await expect(dismiss).toHaveCount(0, { timeout: 5_000 }).catch(() => undefined);
  }
}

async function openGitPanel(page: Page) {
  await openBottomTab(page, "git");
  await expect(page.getByTestId("git-strip")).toBeVisible({ timeout: 30_000 });
  await dismissTips(page);
}

/** Other chats keep hidden Git panels mounted, and another stage includes the tab label in its title bar. */
async function shownGitPanel(page: Page, label: string): Promise<Locator> {
  const tab = page.locator('[data-testid="tab-git"], [data-testid="stage-tab-git"]').filter({ visible: true }).first();
  await expect(tab).toBeVisible({ timeout: 20_000 });
  if ((await tab.getAttribute("aria-expanded")) !== "true") await tab.click();
  await expect(tab).toHaveAttribute("aria-expanded", "true");
  const panel = page.locator(`[id="${await tab.getAttribute("aria-controls")}"]`);
  const scope = panel.getByTestId("git-scope");
  await expect(scope).toBeVisible({ timeout: 20_000 });
  if (!((await scope.textContent()) ?? "").includes(label)) {
    await scope.click();
    await page.getByTestId("git-scope-item").filter({ hasText: label }).first().click();
  }
  await expect(scope).toContainText(label);
  return panel;
}

async function setBranchMenuOpen(root: Page | Locator, open: boolean) {
  const trigger = root.getByTestId("git-branch");
  await expect(trigger).toBeVisible({ timeout: 20_000 });
  if (((await trigger.getAttribute("aria-expanded")) === "true") !== open) {
    await trigger.click();
  }
}

/** PR evidence: the current screen in light and dark, at the journey's width and, unless a menu is open, at 390 px. */
async function captureScreens(page: Page, testInfo: TestInfo, name: string, options: { keepViewport?: boolean } = {}) {
  const viewport = page.viewportSize();
  const widths = options.keepViewport || !viewport ? [undefined] : [undefined, 390];
  for (const width of widths) {
    if (width && viewport) await page.setViewportSize({ width, height: viewport.height });
    for (const colorScheme of ["light", "dark"] as const) {
      await page.emulateMedia({ colorScheme });
      await page.screenshot({ path: testInfo.outputPath(`${name}-${width ?? viewport?.width ?? "default"}-${colorScheme}.png`) });
    }
    if (width && viewport) await page.setViewportSize(viewport);
  }
  await page.emulateMedia({ colorScheme: null });
}

export async function runWorktreeInspectionQualificationJourney(args: {
  page: Page;
  context: BrowserContext;
  request: APIRequestContext;
  testInfo: TestInfo;
}): Promise<void> {
  const { page, context, request, testInfo } = args;
  await page.setViewportSize({ width: 1600, height: 1000 });

  const baseDir = e2eTempDir(request, "wt-qual");
  const repoAlpha = path.join(baseDir, "repo-alpha");
  const repoBeta = path.join(baseDir, "repo-beta");
  const slotA = path.join(baseDir, "slot-a");
  const slotB = path.join(baseDir, "slot-b");
  mkdirSync(path.join(repoAlpha, "src"), { recursive: true });
  mkdirSync(path.join(repoBeta, "src"), { recursive: true });
  mkdirSync(slotA, { recursive: true });
  mkdirSync(slotB, { recursive: true });

  runGit(repoAlpha, "init", "-b", "main");
  writeFileSync(path.join(repoAlpha, "src", "shared.ts"), "export const checkout = 'alpha-primary';\n");
  runGit(repoAlpha, "add", "-A");
  runGit(repoAlpha, "commit", "-m", "init alpha");

  runGit(repoBeta, "init", "-b", "main");
  writeFileSync(path.join(repoBeta, "src", "beta.ts"), "export const beta = 'beta-primary';\n");
  runGit(repoBeta, "add", "-A");
  runGit(repoBeta, "commit", "-m", "init beta");

  // Two sibling checkouts with identical leaf directory name ("wt") and modified src/shared.ts.
  const workerOneDir = path.join(slotA, "wt");
  const workerTwoDir = path.join(slotB, "wt");
  const staleExternalDir = path.join(baseDir, "wt-stale-external");
  runGit(repoAlpha, "worktree", "add", "-b", "feat/worker-one", workerOneDir, "HEAD");
  runGit(repoAlpha, "worktree", "add", "-b", "feat/worker-two", workerTwoDir, "HEAD");
  runGit(repoAlpha, "worktree", "add", "-b", "feat/stale-external", staleExternalDir, "HEAD");
  rmSync(staleExternalDir, { recursive: true, force: true });

  const commonDir = path.resolve(repoAlpha, runGit(repoAlpha, "rev-parse", "--git-common-dir"));
  const staleGitdirFile = path.join(commonDir, "worktrees", "wt-stale-external", "gitdir");
  expect(existsSync(staleGitdirFile)).toBe(true);

  writeFileSync(path.join(workerOneDir, "src", "shared.ts"), "export const checkout = 'worker-one-edit';\n");
  writeFileSync(path.join(workerTwoDir, "src", "shared.ts"), "export const checkout = 'worker-two-edit';\n");

  const created = await apiCreateProjectWithRoot(request, repoAlpha, e2eUniqueLabel("Worktree qual"));
  await apiAttachProjectRoot(request, created.id, repoBeta, "beta");

  await seedAppState(page);
  await gotoShell(page);
  await activateProject(page, created.id);
  await dismissTips(page);
  const sessionId = await settledChatSessionId(page);

  await openGitPanel(page);
  // Select repo-alpha explicitly when multi-repo project starts on All repositories.
  const scopeTrigger = page.getByTestId("git-scope");
  await expect(scopeTrigger).toBeVisible({ timeout: 20_000 });
  await scopeTrigger.click();
  await page.getByTestId("git-scope-item").filter({ hasText: "repo-alpha" }).first().click();
  await expect(scopeTrigger).toContainText("repo-alpha");

  // Open Branch and checkout in Window 1: verify identical basename checkouts disambiguate and pin worker-one.
  await setBranchMenuOpen(page, true);
  const selectorWin1 = page.getByTestId("git-worktree-selector");
  await expect(selectorWin1).toBeVisible({ timeout: 20_000 });
  await expect(selectorWin1).toContainText("slot-a/wt");
  await expect(selectorWin1).toContainText("slot-b/wt");
  const optionsWin1 = page.getByTestId("git-worktree-option");
  await expect
    .poll(async () => optionsWin1.count(), { timeout: 20_000 })
    .toBeGreaterThanOrEqual(3);

  await optionsWin1.filter({ hasText: "feat/worker-one" }).first().click();
  await expect(page.getByTestId("git-branch")).toContainText("feat/worker-one");
  await setBranchMenuOpen(page, false);
  await expect(page.getByTestId("git-count")).toContainText("1", { timeout: 20_000 });
  if ((await page.getByTestId("git-count").getAttribute("aria-expanded")) !== "true") {
    await page.getByTestId("git-count").click();
  }
  await expect(page.getByTestId("git-files")).toContainText("shared.ts", { timeout: 20_000 });

  // Open Window 2 on the same project and select worker-two independently without disturbing Window 1.
  const secondWindow = await context.newPage();
  try {
    await secondWindow.setViewportSize({ width: 1600, height: 1000 });
    await seedAppState(secondWindow);
    await gotoShell(secondWindow);
    await activateProject(secondWindow, created.id);
    await dismissTips(secondWindow);
    await openGitPanel(secondWindow);

    const scopeTrigger2 = secondWindow.getByTestId("git-scope");
    await expect(scopeTrigger2).toBeVisible({ timeout: 20_000 });
    await scopeTrigger2.click();
    await secondWindow.getByTestId("git-scope-item").filter({ hasText: "repo-alpha" }).first().click();
    await expect(scopeTrigger2).toContainText("repo-alpha");

    // Window 2 starts following primary ("main"), proving Window 1's pin did not leak across windows.
    await expect(secondWindow.getByTestId("git-branch")).toContainText("main");
    await setBranchMenuOpen(secondWindow, true);
    await secondWindow.getByTestId("git-worktree-option").filter({ hasText: "feat/worker-two" }).first().click();
    await expect(secondWindow.getByTestId("git-branch")).toContainText("feat/worker-two");
    await setBranchMenuOpen(secondWindow, false);
    await expect(secondWindow.getByTestId("git-checkout-directory")).toContainText("slot-b/wt");

    // Window 1 remains pinned to feat/worker-one (slot-a/wt).
    await expect(page.getByTestId("git-branch")).toContainText("feat/worker-one");
    await expect(page.getByTestId("git-checkout-directory")).toContainText("slot-a/wt");

    // Switch Window 1 to repo-beta and back: per-repository pin in repo-alpha is preserved.
    await scopeTrigger.click();
    await page.getByTestId("git-scope-item").filter({ hasText: "beta" }).first().click();
    await expect(scopeTrigger).toContainText("beta");
    await expect(page.getByTestId("git-branch")).toContainText("main");
    await scopeTrigger.click();
    await page.getByTestId("git-scope-item").filter({ hasText: "repo-alpha" }).first().click();
    await expect(scopeTrigger).toContainText("repo-alpha");
    await expect(page.getByTestId("git-branch")).toContainText("feat/worker-one");

    // Bind a managed chat worktree while inspecting feat/worker-one and verify removal blockers.
    await setBranchMenuOpen(page, true);
    await page.getByTestId("git-worktree-show-default").click();
    await expect(page.getByTestId("git-branch")).toContainText("main");

    await setBranchMenuOpen(page, true);
    await page.getByTestId("git-worktree-bind-open").click();
    await page.getByTestId("git-worktree-branch").fill("session/e2e-managed");
    await page.getByTestId("git-worktree-create").click();
    await expect(page.getByTestId("git-checkout-create-modal")).toHaveCount(0, { timeout: 30_000 });

    await expect
      .poll(
        async () => {
          const view = await apiJson<GitWorktreeView>(
            request,
            "GET",
            `/v1/sessions/${encodeURIComponent(sessionId)}/git-worktree`,
          );
          return view.bound && view.state === "ready" && Boolean(view.worktree_id);
        },
        { timeout: 30_000 },
      )
      .toBe(true);
    const managedPath = worktreePathForBranch(repoAlpha, "session/e2e-managed");

    // Pin inspection to feat/worker-one while session/e2e-managed is bound and dirty.
    await setBranchMenuOpen(page, true);
    await page.getByTestId("git-worktree-option").filter({ hasText: "feat/worker-one" }).first().click();
    await expect(page.getByTestId("git-branch")).toContainText("feat/worker-one");
    await setBranchMenuOpen(page, false);

    writeFileSync(path.join(managedPath, "dirty-blocker.txt"), "uncommitted blocker\n");
    await expect(page.getByTestId("git-worktree-unbind")).toBeVisible({ timeout: 20_000 });
    await page.getByTestId("git-worktree-unbind").click();
    const unbindModal = page.getByTestId("git-worktree-unbind-modal");
    await expect(unbindModal).toBeVisible();
    await expect(unbindModal).toContainText("session/e2e-managed");
    await page.getByTestId("git-worktree-unbind-confirm").click();
    await expect(unbindModal.getByRole("alert")).toBeVisible({ timeout: 15_000 });
    await expect(page.getByTestId("git-worktree-blocker-action")).toBeVisible();
    expect(readFileSync(path.join(managedPath, "dirty-blocker.txt"), "utf8")).toBe("uncommitted blocker\n");
    expect(readFileSync(path.join(workerOneDir, "src", "shared.ts"), "utf8")).toBe(
      "export const checkout = 'worker-one-edit';\n",
    );

    // Clean the managed worktree blocker and confirm removal; verify worker-one and unrelated stale registration survive.
    rmSync(path.join(managedPath, "dirty-blocker.txt"), { force: true });
    await page.getByTestId("git-worktree-unbind-confirm").click();
    await expect(unbindModal).toHaveCount(0, { timeout: 30_000 });
    expect(existsSync(managedPath)).toBe(false);
    expect(existsSync(workerOneDir)).toBe(true);
    expect(readFileSync(path.join(workerOneDir, "src", "shared.ts"), "utf8")).toBe(
      "export const checkout = 'worker-one-edit';\n",
    );
    expect(readFileSync(path.join(workerTwoDir, "src", "shared.ts"), "utf8")).toBe(
      "export const checkout = 'worker-two-edit';\n",
    );
    expect(existsSync(staleGitdirFile)).toBe(true);

    // A pick belongs to one chat: chat B shows its own worktree and chat A keeps its pick.
    await setBranchMenuOpen(page, true);
    await page.getByTestId("git-worktree-option").filter({ hasText: "feat/worker-one" }).first().click();
    await expect(page.getByTestId("git-branch")).toContainText("feat/worker-one");
    await setBranchMenuOpen(page, false);
    await apiSeedSessionTranscript(request, sessionId, transcriptMessages([
      { id: crypto.randomUUID(), role: "user", content: "Inspect worktrees", seq: 1, ord: 1 },
    ]));
    await expect(page.getByTestId("new-chat-btn")).toBeEnabled({ timeout: 30_000 });
    const chatB = await openNewChatSession(page);
    expect(chatB).not.toBe(sessionId);
    let panel = await shownGitPanel(page, "repo-alpha");
    await expect(panel.getByTestId("git-branch")).toContainText("main");
    await setBranchMenuOpen(panel, true);
    await page.getByTestId("git-worktree-bind-open").click();
    await page.getByTestId("git-worktree-branch").fill("session/e2e-chat-b");
    await page.getByTestId("git-worktree-create").click();
    await expect(page.getByTestId("git-checkout-create-modal")).toHaveCount(0, { timeout: 30_000 });
    await expect(panel.getByTestId("git-branch")).toContainText("session/e2e-chat-b", { timeout: 30_000 });

    await openSessionRow(page, sessionId);
    panel = await shownGitPanel(page, "repo-alpha");
    await expect(panel.getByTestId("git-branch")).toContainText("feat/worker-one", { timeout: 20_000 });
    await openSessionRow(page, chatB);
    panel = await shownGitPanel(page, "repo-alpha");
    await expect(panel.getByTestId("git-branch")).toContainText("session/e2e-chat-b", { timeout: 20_000 });

    // Files: chat B's root carries its chat worktree, and chat A's root shows and changes its pick.
    await page.getByTestId("project-files-entry").click();
    await expect(page.getByTestId("files-tree")).toBeVisible({ timeout: 20_000 });
    const alphaRoot = page.locator('[data-testid="files-tree-dir"][data-isroot="true"]').filter({ hasText: "repo-alpha" }).first();
    const alphaTag = alphaRoot.getByTestId("files-root-worktree-tag");
    await expect(alphaTag).toHaveText("session/e2e-chat-b", { timeout: 30_000 });
    await expect(alphaTag).not.toHaveAttribute("data-picked", "true");
    await captureScreens(page, testInfo, "root-tag-chat-worktree");

    // Files stays open beside the chat, so the switch is the session row itself.
    await page.locator(`[data-testid="focused-session-list"] [data-session-id="${sessionId}"]`).click();
    await expect(alphaTag).toHaveText("feat/worker-one", { timeout: 30_000 });
    await expect(alphaTag).toHaveAttribute("data-picked", "true");

    const openRootMenu = async () => {
      await alphaRoot.locator(".den-files-tree__label--dir").click({ button: "right" });
      await expect(page.getByTestId("files-ctx-show-worktree")).toBeVisible({ timeout: 10_000 });
    };
    const chooseRootWorktree = async (branch: string) => {
      await openRootMenu();
      await page.getByTestId("files-ctx-show-worktree").click();
      await page.getByTestId("files-ctx-worktree-option").filter({ hasText: branch }).click();
    };
    await openRootMenu();
    await page.getByTestId("files-ctx-show-worktree").click();
    await expect(page.getByTestId("files-ctx-worktree-option").filter({ hasText: "feat/worker-two" })).toBeVisible();
    await captureScreens(page, testInfo, "root-menu-show-worktree", { keepViewport: true });
    await page.getByTestId("files-ctx-worktree-option").filter({ hasText: "feat/worker-two" }).click();
    await expect(alphaTag).toHaveText("feat/worker-two", { timeout: 30_000 });
    await expect(alphaTag).toHaveAttribute("data-picked", "true");
    await captureScreens(page, testInfo, "root-tag-picked");
    panel = await shownGitPanel(page, "repo-alpha");
    await expect(panel.getByTestId("git-branch")).toContainText("feat/worker-two", { timeout: 20_000 });
    await setBranchMenuOpen(panel, true);
    await captureScreens(page, testInfo, "git-panel-worktrees", { keepViewport: true });
    await setBranchMenuOpen(panel, false);
    await page.keyboard.press("Escape");
    await expect(panel).toBeHidden();

    // Show project folder returns chat A's root to its default.
    await openRootMenu();
    await page.getByTestId("files-ctx-show-default-worktree").click();
    await expect(alphaTag).toHaveCount(0, { timeout: 30_000 });
    panel = await shownGitPanel(page, "repo-alpha");
    await expect(panel.getByTestId("git-branch")).toContainText("main", { timeout: 20_000 });
    await page.keyboard.press("Escape");
    await expect(panel).toBeHidden();

    // A picked worktree whose folder is removed drops back to the default, and the tree still loads.
    const alphaRootId = created.roots[0]!.id;
    await chooseRootWorktree("feat/worker-two");
    await expect(alphaTag).toHaveText("feat/worker-two", { timeout: 30_000 });
    rmSync(workerTwoDir, { recursive: true, force: true });
    await expect(alphaTag).toHaveCount(0, { timeout: 30_000 });
    const alphaSrcDir = page.locator(`[data-testid="files-tree-dir"][data-root="${alphaRootId}"][data-path="src"]`);
    await expect(alphaSrcDir).toBeVisible({ timeout: 20_000 });
    const alphaSrcToggle = alphaSrcDir.getByTestId("files-tree-dir-toggle");
    if ((await alphaSrcToggle.getAttribute("aria-expanded")) !== "true") {
      await alphaSrcToggle.click();
    }
    const alphaSharedFile = page.locator(
      `[data-testid="files-tree-file"][data-root="${alphaRootId}"][data-path="src/shared.ts"]`,
    );
    await expect(alphaSharedFile).toBeVisible({ timeout: 20_000 });
    await alphaSharedFile.click();
    await expect(
      page.getByTestId("files-editor-host").filter({ visible: true }).locator(".cm-content"),
    ).toContainText("alpha-primary", { timeout: 20_000 });
    await expect(page.getByTestId("files-tree").getByRole("alert")).toHaveCount(0);

    await page.screenshot({ path: testInfo.outputPath("worktree-qualification-win1.png") });
    await secondWindow.screenshot({ path: testInfo.outputPath("worktree-qualification-win2.png") });
  } finally {
    await secondWindow.close();
  }
}
