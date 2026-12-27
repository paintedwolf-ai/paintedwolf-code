import path from "node:path";
import { expect, type Locator } from "@playwright/test";
import {
  apiJson, apiPostPrompt, bootstrapChatSession, liveChatStage, openSessionRow,
  settledChatSessionId, waitForSessionReady, waitHarnessConnected, webE2e,
} from "./helpers.ts";
import { manualHarnessTools } from "./manual-harness-tools.ts";

async function expand(row: Locator) {
  await expect(row).toBeVisible();
  if (await row.getAttribute("data-expanded") !== "true") {
    await row.locator(":scope > .den-transcript-disclosure-header").click();
  }
  await expect(row).toHaveAttribute("data-expanded", "true");
}

webE2e("a chat can read its saved SQL rows and reopen the command receipt", async ({ page, request }) => {
  const project = await bootstrapChatSession(page, request);
  const session = await settledChatSessionId(page);
  const db = `"$db/${project.roots[0]!.label}.db"`;
  const read = `sqlite3 ${db} "SELECT title FROM books"`;
  const showReceipt = async (phase: string) => {
    const span = liveChatStage(page).getByTestId("activity-span-card").last();
    await expand(span);
    const card = span.getByTestId("action-card").last();
    await expand(card);
    await expect(card).toHaveAttribute("data-status", "done");
    await expect(card.getByTestId("action-ran")).toContainText("SELECT title FROM books");
    await expect(card.getByTestId("action-link-receipt")).toBeVisible();
    const dir = process.env.PW_DESKTOP_CAPTURE_DIR;
    if (dir) await page.screenshot({ animations: "disabled", path: path.join(dir, phase + ".png") });
  };
  await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  try {
    const prompt = await apiPostPrompt(request, session, { text: "Save the book title and check the table." });
    expect(prompt.ok(), await prompt.text()).toBe(true);
    const driver = manualHarnessTools(request, session);
    const save = `sqlite3 ${db} "CREATE TABLE books(title); INSERT INTO books VALUES('Cloud atlas')"`;
    await driver.completed(await driver.invoke("command", { command: save }));
    const output = await driver.completed(await driver.invoke("command", { command: read }));
    expect(output).toContain("Cloud atlas");
    await showReceipt("live");
    const pending = await apiJson<{ id: string }>(request, "GET", `/harness/llm/pending?wait=30000&session_id=${session}`);
    await apiJson(request, "POST", "/harness/llm/respond", { id: pending.id, content: "The table contains Cloud atlas." });
    await waitForSessionReady(request, session);
    await page.reload();
    await waitHarnessConnected(page);
    if (await settledChatSessionId(page) !== session) await openSessionRow(page, session);
    await showReceipt("reload");
  } finally {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Done." });
  }
});
