import { mkdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import { expect, type Locator, type Page } from "@playwright/test";
import type { Message } from "../src/api/types.ts";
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

async function capture(page: Page, dir: string, name: string, id: string) {
  const span = liveChatStage(page).locator(`[data-testid="activity-span-card"][data-tool-call-ids~="${id}"]`);
  await expand(span);
  const cards = span.getByTestId("action-card");
  await expect(cards.first()).toBeVisible();
  await expect(cards.first()).toHaveAttribute("data-status", /^(done|error)$/);
  await expect(span.locator('[data-testid="action-card"][data-status="running"]')).toHaveCount(0);
  await span.scrollIntoViewIfNeeded();
  await page.screenshot({ animations: "disabled", path: path.join(dir, name + "-overview.png") });
  const rows = [];
  for (const [index, card] of (await cards.all()).entries()) {
    await expand(card);
    const command = card.getByTestId("action-ran").locator("code");
    await expect(command).toBeVisible();
    await command.scrollIntoViewIfNeeded();
    await page.screenshot({ animations: "disabled", path: path.join(dir, name + "-step-" + (index + 1) + ".png") });
    rows.push({
      status: await card.getAttribute("data-status"),
      command: await command.innerText(),
      records: await card.locator('[data-testid^="action-link-"]').evaluateAll(nodes => nodes.map(node => node.getAttribute("data-testid"))),
      displayed: await card.innerText(),
    });
  }
  writeFileSync(path.join(dir, name + ".json"), JSON.stringify(rows, null, 2));
  return rows.map(({ status, command, records }) => ({ status, command, records }));
}

const prompts = {
  read: "Read the saved book title.",
  save: "Save Cloud atlas on my private reading list.",
  stopped: "Save Cloud atlas, check the missing list, then add Dune only if the check succeeds.",
  file: "Look up the saved title, then put it in reading-list.txt.",
};

for (const scenario of ["read", "save", "stopped", "file"] as const) {
  for (const mode of ["sql", "shell"] as const) {
    const label = scenario + "-" + mode;
    webE2e("paired command receipt " + label, async ({ page, request }, info) => {
      const dir = process.env.PW_DESKTOP_CAPTURE_DIR || info.outputPath("captures");
      mkdirSync(dir, { recursive: true });
      await page.setViewportSize({ width: 1440, height: 1080 });
      const project = await bootstrapChatSession(page, request);
      const session = await settledChatSessionId(page);
      const driver = manualHarnessTools(request, session);
      const sqlite = `sqlite3 "$db/${project.roots[0]!.label}.db"`;
      const shelf = '"$scratch/books.txt"';
      const print = "printf 'Cloud atlas\\n'";
      const create = "CREATE TABLE books(title); INSERT INTO books VALUES('Cloud atlas')";
      const save = mode === "sql" ? `${sqlite} "${create}"` : `${print} > ${shelf}`;
      const read = mode === "sql" ? `${sqlite} "SELECT title FROM books"` : `cat ${shelf}`;
      const commands = {
        read, save,
        stopped: mode === "sql"
          ? `${sqlite} "${create}; SELECT title FROM missing; INSERT INTO books VALUES('Dune')"`
          : `${save} && cat "$scratch/missing.txt" && printf 'Dune\\n' >> ${shelf}`,
        file: `${read} && ${print} > reading-list.txt`,
      };
      const start = async (text: string) => {
        const response = await apiPostPrompt(request, session, { text });
        expect(response.ok(), await response.text()).toBe(true);
      };
      const nextTurn = async () => {
        const pending = await apiJson<{ id: string; pending: boolean }>(request, "GET", `/harness/llm/pending?wait=30000&session_id=${session}`);
        expect(pending.pending).toBe(true);
        return pending.id;
      };
      const finish = async (content: string, turn?: string) => {
        await apiJson(request, "POST", "/harness/llm/respond", { id: turn ?? await nextTurn(), content });
        await waitForSessionReady(request, session);
      };
      const run = async (command: string) => {
        const content = await driver.completed(await driver.invoke("command", { command }));
        const result = JSON.parse(content.slice(content.indexOf("{"))) as { status: number; stdout: string };
        expect(result.status, content).toBe(0);
        return result.stdout;
      };
      await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
      try {
        if (scenario === "read" || scenario === "file") {
          await start(prompts.save);
          await run(save);
          await finish("Saved the title.");
        }
        await start(prompts[scenario]);
        let progress: string | undefined;
        if (scenario === "file") {
          await driver.loadTools("update_progress");
          const raw = await driver.completed(await driver.invoke("update_progress", {
            replace: [{ label: "Write the saved title to reading-list.txt" }],
          }));
          [progress] = (JSON.parse(raw) as { added_item_ids: string[] }).added_item_ids;
          expect(progress).toBeTruthy();
        }
        const id = await driver.invoke("command", { command: commands[scenario] });
        const result = async () => {
          const body = await apiJson<{ messages: Message[] }>(request, "GET", `/v1/sessions/${session}/messages`);
          return body.messages.find((m) => m.tool_result?.tool_call_id === id)?.tool_result;
        };
        const turn = await nextTurn();
        const tool = await result();
        const receipt = tool?.command_program;
        if (!receipt || receipt.status_code === undefined) throw new Error("Missing settled command receipt for " + label);
        writeFileSync(path.join(dir, label + "-receipt.json"), JSON.stringify(receipt, null, 2));
        if (progress && receipt.status_code === 0) {
          await driver.completed(await driver.invoke("update_progress", {
            update: [{ id: progress, state: "done" }],
          }));
          await finish("The command finished.");
        } else {
          await finish(scenario === "stopped" ? "The check failed." : "The command finished.", turn);
        }
        await expect(liveChatStage(page).getByTestId("composer-send")).toBeVisible();
        const live = await capture(page, dir, label + "-live", id);
        await page.reload();
        await waitHarnessConnected(page);
        if (await settledChatSessionId(page) !== session) await openSessionRow(page, session);
        const reloaded = await capture(page, dir, label + "-reload", id);
        expect((await result())?.command_program?.id).toBe(receipt.id);
        expect(reloaded).toEqual(live);
        expect(receipt.status_code === 0).toBe(scenario !== "stopped");
        if (scenario === "read" || scenario === "file") expect(tool!.content).toContain("Cloud atlas");
        if (scenario !== "read") {
          await start("Check which titles were saved.");
          const titles = await run(scenario === "file" ? "cat reading-list.txt" : read);
          await finish("I checked the saved titles.");
          expect(titles).toBe("Cloud atlas\n");
        }
      } finally {
        await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Done." });
      }
    });
  }
}
