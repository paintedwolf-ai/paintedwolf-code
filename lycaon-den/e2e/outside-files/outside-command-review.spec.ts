import { chmodSync, mkdtempSync, readFileSync, realpathSync, rmSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import path from "node:path";
import { expect, type APIRequestContext, type Page } from "@playwright/test";
import type { SourceComparison, SourceWalkResponse, SourceWorkspace } from "../../src/api/types.ts";
import {
  apiConfig, apiPostPrompt, bootstrapActiveProject, e2eTempDir, e2eUniqueLabel,
  liveChatStage, settledChatSessionId, waitForChatComposerReady, webE2e,
} from "../helpers.ts";
import { settleOutsideCommand } from "./settle-outside-command.ts";
import { manualHarnessTools } from "../manual-harness-tools.ts";

function outsideFixture(request: APIRequestContext) {
  const folder = process.env.LYCAON_E2E_DOCKER_PROJECT
    ? e2eTempDir(request, "outside command")
    : mkdtempSync(path.join(homedir(), "paintedwolf outside command-"));
  return realpathSync(folder);
}

function quotePath(value: string): string {
  return "'" + value.replaceAll("'", "'\\''") + "'";
}

async function openChatReview(page: Page, projectId: string) {
  await page.evaluate((id) => {
    const h = (window as unknown as { __harness: { openReviewLens(id: string, scope: { kind: "session" }): unknown } }).__harness;
    h.openReviewLens(id, { kind: "session" });
  }, projectId);
  await expect(page.getByTestId("review-lens")).toBeVisible();
}

webE2e("outside command changes reach chat Files and Review with explicit coverage gaps", async ({ page, request }) => {
  const root = e2eTempDir(request, "outside-command-project");
  const observed = outsideFixture(request);
  const unreadable = outsideFixture(request);
  const file = "notes.txt";
  const changedPath = path.join(observed, file);
  const projectContents = "Project copy contents.\n";
  const outsideMarker = "Outside-only suffix.";
  const newContents = `${projectContents}${outsideMarker}\n`;
  writeFileSync(path.join(root, file), projectContents);
  writeFileSync(changedPath, "Original contents.\n");
  writeFileSync(path.join(unreadable, "other.txt"), "Coverage fixture.\n");
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  try {
    const project = await bootstrapActiveProject(page, request, root, e2eUniqueLabel("Outside command review"));
    await waitForChatComposerReady(page);
    const sessionId = await settledChatSessionId(page);
    await expect.poll(async () => {
      const response = await request.get(`${apiUrl}/v1/projects/${project.id}/source/workspace`, { headers });
      expect(response.ok(), await response.text()).toBeTruthy();
      return (await response.json() as SourceWorkspace).inventory.complete;
    }, { timeout: 30_000 }).toBe(true);
    const manual = await request.post(`${apiUrl}/harness/llm/auto`, { headers, data: { enabled: false } });
    expect(manual.ok(), await manual.text()).toBeTruthy();
    const prompt = await apiPostPrompt(request, sessionId, { text: "Copy the project note to the outside fixture, then test observation of a second folder." });
    expect(prompt.ok(), await prompt.text()).toBeTruthy();
    const driver = manualHarnessTools(request, sessionId);
    await driver.loadTools("command", "update_progress");
    await driver.completed(await driver.invoke("update_progress", {
      replace: [
        { label: "Copy the project note" },
        { label: "Check observation of the second folder" },
      ],
    }));
    const copy = await driver.invoke("command", {
      command: `external -- sh -c 'cp -- "$1" "$2" && printf "%s\\n" "$3" >> "$2"' sh ${quotePath(file)} ${quotePath(changedPath)} ${quotePath(outsideMarker)}`,
      capability_request: { write_root: observed },
    });
    await settleOutsideCommand(request, sessionId, copy);
    expect(readFileSync(changedPath, "utf8")).toBe(newContents);
    expect(readFileSync(path.join(root, file), "utf8")).toBe(projectContents);

    const chmod = await driver.invoke("command", {
      command: `external -- chmod 000 ${quotePath(unreadable)}`,
      capability_request: { write_root: unreadable },
    });
    const gap = await settleOutsideCommand(request, sessionId, chmod);
    expect(statSync(unreadable).mode & 0o777).toBe(0);
    const resume = await request.post(`${apiUrl}/harness/llm/auto`, { headers, data: { enabled: true } });
    expect(resume.ok(), await resume.text()).toBeTruthy();
    expect(gap.card_facts).toContainEqual(expect.objectContaining({
      kind: "source_observation",
      source_coverage: expect.arrayContaining([expect.objectContaining({
        folder: unreadable, coverage: "not_observed", reason: "io_error",
      })]),
    }));
    const activity = liveChatStage(page).getByTestId("activity-span-card").last();
    await expect(activity).toBeVisible();
    if (await activity.getAttribute("data-expanded") !== "true") {
      await activity.locator(":scope > .den-transcript-disclosure-header").click();
    }
    const action = activity.locator(`[data-testid="action-card"][data-tool-call-id="${chmod}"]`).last();
    await expect(action).toContainText("File observation incomplete");
    if (await action.getAttribute("data-expanded") !== "true") {
      await action.locator(":scope > .den-transcript-disclosure-header").click();
    }
    await expect(action).toContainText(`${unreadable} was not observed`);

    const response = await request.get(`${apiUrl}/v1/projects/${project.id}/source/walk`, {
      headers, params: { baseline: `session:${sessionId}`, limit: 100 },
    });
    expect(response.ok(), await response.text()).toBeTruthy();
    const review = await response.json() as SourceWalkResponse;
    const recorded = review.files.find((entry) => entry.path === changedPath.slice(1));
    expect(recorded?.root_id).toBeTruthy();
    expect(recorded?.effects).toContainEqual(expect.objectContaining({
      command_id: expect.any(String), cause: "command_window", tool_call_id: copy,
    }));
    expect(review.commands.find((window) => window.tool_call_id === chmod)?.coverage).toContainEqual(
      expect.objectContaining({ path: unreadable.slice(1), coverage: "not_observed", reason: "io_error" }),
    );

    await page.getByTestId("project-files-entry").click();
    await openChatReview(page, project.id);
    const allReviewRows = page.getByTestId("review-lens").getByTestId("changes-row-file");
    await expect(allReviewRows).toHaveCount(1);
    const reviewRow = allReviewRows.first();
    await expect(reviewRow).toBeVisible();
    await expect(reviewRow).toHaveAttribute("data-root-id", recorded!.root_id);
    await expect(reviewRow).toHaveAttribute("data-path", changedPath.slice(1));
    await expect(reviewRow).toContainText(file);
    await expect(reviewRow.locator(".den-review-row__dir[data-outside]")).toHaveText(observed);
    const reviewComparison = page.waitForResponse((res) =>
      res.url().includes(`/v1/projects/${project.id}/source/comparison?`) &&
      res.url().includes("file_id="));
    await reviewRow.click();
    const comparisonRes = await reviewComparison;
    expect(comparisonRes.ok()).toBe(true);
    const comparison = (await comparisonRes.json()) as SourceComparison;
    expect(comparison.before?.content).toBe("Original contents.\n");
    expect(comparison.after?.content).toBe(newContents);
    await expect(page.getByTestId("files-editor-host").filter({ visible: true })).toContainText(outsideMarker);
    await page.getByTestId("files-tab-close").filter({ visible: true }).click();
    await expect(page.getByTestId("files-tab")).toHaveCount(0);
    await expect(page.getByTestId("review-command-coverage").filter({ hasText: unreadable })).toBeVisible();

    await page.getByTestId("files-pane-files").click();
    await expect(page.getByTestId("files-tree-outside-section")).toBeVisible();
    const location = page.getByRole("button", { name: new RegExp(`^(Expand|Collapse) ${path.basename(observed)}$`) });
    const locationId = await location.getAttribute("data-root");
    expect(locationId).toBeTruthy();
    expect(locationId).not.toBe(project.id);
    if (await location.getAttribute("aria-expanded") !== "true") await location.click();
    const row = page.locator(`[data-testid="files-tree-file"][data-root="${locationId}"]`).filter({ hasText: file });
    await expect(row.getByTestId("files-tree-scope-mark")).toHaveAttribute("data-kind", "changed");
    const openOutsideDoc = page.waitForResponse((res) =>
      res.request().method() === "POST" &&
      new URL(res.url()).pathname === `/v1/projects/${project.id}/editor-documents`,
    );
    await row.click();
    const openedRes = await openOutsideDoc;
    expect(openedRes.ok()).toBe(true);
    const openedBody = openedRes.request().postDataJSON() as { root_id?: string; path?: string; file_id?: string };
    const openedJson = (await openedRes.json()) as { file_id?: string; path?: string };
    expect(openedBody.root_id || openedBody.file_id).toBeTruthy();
    expect(openedJson.path).toBe(changedPath.slice(1));
    await expect(page.getByTestId("files-editor-host").filter({ visible: true })).toContainText(outsideMarker);
    // Project homonymous file remains untouched with its own distinct contents.
    expect(readFileSync(path.join(root, file), "utf8")).toBe(projectContents);
  } finally {
    await request.post(`${apiUrl}/harness/llm/auto`, { headers, data: { enabled: true } });
    chmodSync(unreadable, 0o700);
    for (const folder of [observed, unreadable]) rmSync(folder, { recursive: true, force: true });
  }
});
