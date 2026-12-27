import { expect } from "@playwright/test";
import type { SessionDatabase } from "../src/api/types.ts";
import { bootstrapActiveProject, modelIndependentWebE2e, settledChatSessionId } from "./helpers.ts";

modelIndependentWebE2e("long SQL stays readable beside the database decision", async ({ page, request }, testInfo) => {
  const project = await bootstrapActiveProject(page, request);
  const session = await settledChatSessionId(page);
  const statement = "DELETE FROM work WHERE name IN (\n" +
    Array.from({ length: 60 }, (_, i) => `'item ${i}'`).join(",\n") + ",\n'" + "x".repeat(400) + "')";
  const row: SessionDatabase = {
    root_id: project.id, name: "work.db", label: "Work", generation: 3, bytes: 512,
    partial: false, read_only: false, last_commit: "",
    plans: [{
      proposal_id: "1".repeat(64), digest: "a".repeat(64), operation: "sql", state: "awaiting_approval",
      files: 0, generation: 3, parameter_count: 0, statement,
      impacts: [{ table: "work", effect: "delete_filtered", existing_rows: 60 }],
      allowed_actions: ["authorize", "decline"],
    }],
  };
  await page.route(`**/v1/sessions/${session}/databases`, (route) =>
    route.fulfill({ json: { entries: [row], coverage: { gaps: [] } } }));
  await page.getByTestId("project-files-entry").click();
  await expect(page.getByTestId("files-tree")).toBeVisible();
  await page.evaluate((id) => {
    const h = (window as unknown as { __harness: { openReviewLens(id: string, scope: { kind: string }): unknown } }).__harness;
    h.openReviewLens(id, { kind: "session" });
  }, project.id);
  await expect(page.getByTestId("review-lens")).toBeVisible();
  await page.getByRole("button", { name: "Database reviews" }).click();
  const box = page.getByRole("region", { name: "SQL statement" });
  const allow = page.getByRole("button", { name: "Authorize one retry" });
  await expect(box).toHaveText(statement);
  for (const width of [1280, 800]) {
    await page.setViewportSize({ width, height: 800 });
    await box.scrollIntoViewIfNeeded();
    await expect(allow).toBeInViewport();
    await expect.poll(() => box.evaluate((el) =>
      el.clientHeight > 0 && el.scrollHeight > el.clientHeight && el.scrollWidth <= el.clientWidth)).toBe(true);
    await box.focus();
    await page.keyboard.press("End");
    await expect.poll(() => box.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop)).toBeLessThan(2);
    await expect(allow).toBeInViewport();
    await page.screenshot({ path: process.env.LYCAON_REVIEW_SCREENSHOT
      ? `${process.env.LYCAON_REVIEW_SCREENSHOT}-${width}.png` : testInfo.outputPath(`database-review-${width}.png`) });
  }
});
