import fs from "node:fs";
import path from "node:path";
import { expect, type APIRequestContext, type Locator, type Page, type Response } from "@playwright/test";
import type { CommandProgramReceiptPage, CommandReceiptDocumentPage, Message } from "../src/api/types.ts";
import {
  activateProject,
  apiConfig,
  apiJson,
  apiPostPrompt,
  bootstrapChatSession,
  projectE2e as test,
  expectShellReady,
  liveChatStage,
  openSessionRow,
  seedAppState,
  settledChatSessionId,
  waitForSessionReady,
} from "./helpers.ts";
import { manualHarnessTools, shellWord } from "./manual-harness-tools.ts";
import { runRepoScript } from "./run-script.ts";

type Phase = "live" | "settled" | "reload";
type PendingTurn = { pending: boolean; id: string; session_id: string };
type ReceiptRecord = { phase: Phase; status: number; programId: string | null; limit: string | null; state: string | null; activityRevision: number | null; executionsLength: number; activitiesLength: number };
type DocumentRecord = { phase: Phase; status: number; scopes: string | null; revision: string | null; settled: boolean | null; rowsLength: number; totalRows: number; complete: boolean | null; rowText: string };
type WindowRecord = { phase: Phase; status: number; windowId: string; errorCode: string | null };

async function ensureManualLLM(request: APIRequestContext) {
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  const probe = await request.post(`${apiUrl}/harness/llm/auto`, { headers, data: { enabled: true, text: "Done." } }).catch(() => undefined);
  if (probe?.ok()) return;
  runRepoScript("e2e-sidecar-stop.sh");
  runRepoScript("e2e-sidecar-bg.sh", ["--reuse-built"], {
    envExtra: { LYCAON_LLM_MANUAL: "1", LYCAON_LLM_MOCK: "1" },
  });
  await expect.poll(async () => {
    const health = await request.get(`${apiUrl}/health`).catch(() => undefined);
    return health?.ok() ?? false;
  }, { timeout: 60_000 }).toBe(true);
  const retry = await request.post(`${apiUrl}/harness/llm/auto`, { headers, data: { enabled: true, text: "Done." } });
  expect(retry.ok(), await retry.text()).toBeTruthy();
}

function attachEvidenceRecorder(page: Page) {
  let phase: Phase = "live";
  const receipts: ReceiptRecord[] = [];
  const documents: DocumentRecord[] = [];
  const windows: WindowRecord[] = [];
  const inFlight = new Set<Promise<void>>();

  const record = async (response: Response) => {
    const parsed = new URL(response.url());
    const status = response.status();
    const currentPhase = phase;

    if (parsed.pathname.includes("/program-receipts/")) {
      let body: Partial<CommandProgramReceiptPage> | undefined;
      try { body = (await response.json()) as Partial<CommandProgramReceiptPage>; } catch { /* non-JSON */ }
      receipts.push({
        phase: currentPhase,
        status,
        programId: body?.program?.id ?? null,
        limit: parsed.searchParams.get("limit"),
        state: body?.program?.state ?? null,
        activityRevision: body?.program?.activity_revision ?? null,
        executionsLength: body?.executions?.length ?? 0,
        activitiesLength: body?.activities?.length ?? 0,
      });
      return;
    }

    if (parsed.pathname.endsWith("/program-receipt-document")) {
      let body: Partial<CommandReceiptDocumentPage> | undefined;
      try { body = (await response.json()) as Partial<CommandReceiptDocumentPage>; } catch { /* non-JSON */ }
      documents.push({
        phase: currentPhase,
        status,
        scopes: parsed.searchParams.get("scopes"),
        revision: body?.revision ?? null,
        settled: body?.settled ?? null,
        rowsLength: body?.rows?.length ?? 0,
        totalRows: body?.total_rows ?? 0,
        complete: body?.complete ?? null,
        rowText: (body?.rows ?? []).map((row) => row.text).join("\n"),
      });
      return;
    }

    if (parsed.pathname.includes("/source/command-windows/")) {
      const windowId = parsed.pathname.split("/source/command-windows/")[1]?.split("/")[0] ?? "";
      let body: { code?: string } | undefined;
      try { body = (await response.json()) as { code?: string }; } catch { /* non-JSON */ }
      windows.push({ phase: currentPhase, status, windowId, errorCode: body?.code ?? null });
    }
  };

  page.on("response", (response) => {
    const task = record(response).finally(() => { inFlight.delete(task); });
    inFlight.add(task);
  });

  return {
    setPhase(next: Phase) { phase = next; },
    receipts,
    documents,
    windows,
    async drain() { await Promise.all([...inFlight]); },
  };
}

async function ensureChatView(page: Page) {
  const backToChat = page.getByRole("button", { name: "Back to chat" });
  if (await backToChat.isVisible().catch(() => false)) {
    await backToChat.click();
  }
}

async function expandDisclosure(container: Locator) {
  await expect(container).toBeVisible({ timeout: 30_000 });
  if ((await container.getAttribute("data-expanded")) !== "true") {
    await container.locator(":scope > .den-transcript-disclosure-header").click();
  }
  await expect(container).toHaveAttribute("data-expanded", "true");
}

async function openFoldedCommand(page: Page) {
  await ensureChatView(page);
  const span = liveChatStage(page).getByTestId("activity-span-card").last();
  await expandDisclosure(span);
  const card = span.getByTestId("action-card").first();
  await expandDisclosure(card);
  return { span, card };
}

async function reloadToSession(page: Page, projectId: string, sessionId: string) {
  await page.reload();
  await expect(page.getByTestId("shell")).toHaveAttribute("data-sidecar-status", "connected", { timeout: 60_000 });
  await expectShellReady(page);
  if (await page.getByTestId("home-nav").isVisible().catch(() => false)) {
    await activateProject(page, projectId);
  }
  const current = await settledChatSessionId(page).catch(() => "");
  if (current !== sessionId) {
    await openSessionRow(page, sessionId);
  }
  await expect.poll(() => settledChatSessionId(page), { timeout: 30_000 }).toBe(sessionId);
}

test.describe.serial("portable command desktop smoke", () => {
  test("M10: portable command live-to-settled receipts, document pages, reload persistence, and bounded L01/L07 counts", async ({ page, request }, testInfo) => {
    test.setTimeout(180_000);
    await ensureManualLLM(request);
    const recorder = attachEvidenceRecorder(page);

    await seedAppState(page);
    const project = await bootstrapChatSession(page, request);
    const sessionId = await settledChatSessionId(page);
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });

    const projectRoot = project.roots[0]!.path;
    const gateRelDir = "portable-cmd-gate";
    const gateDir = path.join(projectRoot, gateRelDir);
    fs.mkdirSync(gateDir, { recursive: true });
    const readyRel = `${gateRelDir}/ready`;
    const releaseRel = `${gateRelDir}/release`;
    const readyFile = path.join(projectRoot, readyRel);
    const releaseFile = path.join(projectRoot, releaseRel);
    const driver = manualHarnessTools(request, sessionId);
    let callId: string | undefined;
    let commandSettled = false;

    try {
      const prompt = await apiPostPrompt(request, sessionId, {
        text: "Run a multi-step portable command in desktop Den and report the filtered line.",
      });
      expect(prompt.ok(), await prompt.text()).toBe(true);

      const commandText = [
        "printf 'alpha\\nbeta\\n' | grep alpha",
        `printf 'ready\\n' > ${shellWord(readyRel)}`,
        `while [ ! -f ${shellWord(releaseRel)} ]; do sleep 0.05; done`,
        "ls",
        "printf 'm10-desktop-settled\\n'",
      ].join(" && ");
      callId = await driver.invoke("command", { command: commandText });

      // Wait deterministically until the command has started and reached the in-progress gate.
      await expect.poll(() => fs.existsSync(readyFile), { timeout: 30_000 }).toBe(true);

      // Unconditionally open the live receipt while the command is still in progress.
      const { card: liveCard } = await openFoldedCommand(page);
      const liveReceiptLink = liveCard.getByTestId("action-link-receipt");
      await expect(liveReceiptLink).toBeVisible({ timeout: 15_000 });
      await liveReceiptLink.click();

      const contentPage = page.getByTestId("chat-content-page");
      await expect(contentPage).toBeVisible({ timeout: 15_000 });
      await expect.poll(async () => {
        await recorder.drain();
        const liveReceipt = recorder.receipts.find(
          (entry) => entry.phase === "live" && entry.status === 200 && entry.executionsLength > 0 && entry.programId !== null,
        );
        if (!liveReceipt?.programId) return false;
        const pid = liveReceipt.programId;
        return recorder.documents.some(
          (entry) =>
            entry.phase === "live" &&
            entry.status === 200 &&
            entry.settled === false &&
            entry.rowsLength > 0 &&
            ((entry.scopes?.includes(pid) ?? false) || entry.rowText.includes(pid)),
        );
      }, { timeout: 20_000 }).toBe(true);
      const liveProgramId = recorder.receipts.find(
        (entry) => entry.phase === "live" && entry.status === 200 && entry.executionsLength > 0 && entry.programId !== null,
      )?.programId;
      expect(liveProgramId).toBeTruthy();

      // Release the held command now that the in-progress receipt and unsettled document were observed.
      fs.writeFileSync(releaseFile, "go\n");
      const toolOutput = await driver.completed(callId);
      commandSettled = true;
      expect(toolOutput).toContain("alpha");

      const pending = await apiJson<PendingTurn>(request, "GET", `/harness/llm/pending?wait=30000&session_id=${sessionId}`);
      expect(pending.pending).toBe(true);
      recorder.setPhase("settled");
      await apiJson(request, "POST", "/harness/llm/respond", {
        id: pending.id,
        content: "Desktop portable command completed: alpha.",
      });
      await waitForSessionReady(request, sessionId);
      await ensureChatView(page);
      await expect(liveChatStage(page).getByTestId("transcript-article-assistant").last()).toContainText("Desktop portable command completed: alpha.");

      const { card: settledCard } = await openFoldedCommand(page);
      await expect(settledCard).toHaveAttribute("data-status", "done", { timeout: 15_000 });
      const settledReceiptLink = settledCard.getByTestId("action-link-receipt");
      await expect(settledReceiptLink).toBeVisible({ timeout: 15_000 });
      await settledReceiptLink.click();

      await expect.poll(async () => {
        await recorder.drain();
        return recorder.documents.some(
          (entry) =>
            entry.phase === "settled" &&
            entry.status === 200 &&
            entry.settled === true &&
            entry.rowsLength > 0 &&
            ((entry.scopes?.includes(liveProgramId!) ?? false) || entry.rowText.includes(liveProgramId!)),
        );
      }, { timeout: 20_000 }).toBe(true);

      await expect(contentPage).toBeVisible({ timeout: 15_000 });
      await expect(page.getByTestId("chat-process-pretty-refresh")).toHaveCount(0);
      await recorder.drain();

      const settledPhaseReceipts = recorder.receipts.filter(
        (entry) => entry.phase === "settled" && entry.status === 200,
      );
      if (settledPhaseReceipts.length > 0) {
        // Any settled-phase receipt fetch must be completed for this command.
        expect(
          settledPhaseReceipts.some(
            (entry) => entry.programId === liveProgramId && entry.state === "completed" && entry.executionsLength > 0,
          ),
        ).toBe(true);
      } else {
        // Cached receipt reuse for the same command is valid when live already observed completion.
        expect(
          recorder.receipts.some(
            (entry) =>
              entry.phase === "live" &&
              entry.status === 200 &&
              entry.programId === liveProgramId &&
              entry.state === "completed" &&
              entry.executionsLength > 0,
          ),
        ).toBe(true);
      }

      recorder.setPhase("reload");
      await reloadToSession(page, project.id, sessionId);

      const { card: reloadedCard } = await openFoldedCommand(page);
      await expect(reloadedCard).toHaveAttribute("data-status", "done", { timeout: 15_000 });
      const reloadedReceiptLink = reloadedCard.getByTestId("action-link-receipt");
      await expect(reloadedReceiptLink).toBeVisible({ timeout: 15_000 });
      await reloadedReceiptLink.click();

      await expect.poll(async () => {
        await recorder.drain();
        return recorder.documents.some((entry) => entry.phase === "reload" && entry.status === 200 && entry.settled === true && entry.rowsLength > 0);
      }, { timeout: 20_000 }).toBe(true);

      await ensureChatView(page);
      await reloadedCard.locator(":scope > .den-transcript-disclosure-header").click();
      await expect(reloadedCard).toHaveAttribute("data-expanded", "false");
      await expandDisclosure(reloadedCard);
      await expect(reloadedCard).toHaveAttribute("data-status", "done", { timeout: 15_000 });
      await expect(reloadedCard.getByTestId("action-link-receipt")).toBeVisible({ timeout: 15_000 });
      await page.evaluate(() => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
      await recorder.drain();

      const receiptRevisions = recorder.receipts
        .filter((entry) => entry.status === 200 && entry.activityRevision !== null)
        .map((entry) => entry.activityRevision as number);
      for (let index = 1; index < receiptRevisions.length; index += 1) {
        expect(receiptRevisions[index]).toBeGreaterThanOrEqual(receiptRevisions[index - 1] ?? 0);
      }

      const matchesProgram = (entry: DocumentRecord) =>
        (entry.scopes?.includes(liveProgramId!) ?? false) || entry.rowText.includes(liveProgramId!);
      const liveReceipts = recorder.receipts.filter(
        (entry) => entry.phase === "live" && entry.status === 200 && entry.programId === liveProgramId && entry.executionsLength > 0,
      );
      const liveDocs = recorder.documents.filter(
        (entry) => entry.phase === "live" && entry.status === 200 && entry.rowsLength > 0 && matchesProgram(entry),
      );
      const settledDocs = recorder.documents.filter(
        (entry) => entry.phase === "settled" && entry.status === 200 && entry.settled === true && matchesProgram(entry),
      );
      const reloadDocs = recorder.documents.filter(
        (entry) => entry.phase === "reload" && entry.status === 200 && entry.settled === true && matchesProgram(entry),
      );
      expect(liveReceipts.length).toBeGreaterThanOrEqual(1);
      expect(liveDocs.length).toBeGreaterThanOrEqual(1);
      expect(settledDocs.length).toBeGreaterThanOrEqual(1);
      expect(reloadDocs.length).toBeGreaterThanOrEqual(1);
      expect(reloadDocs[0]?.revision).toBe(settledDocs.at(-1)?.revision);

      const reloadReceipts = recorder.receipts.filter(
        (entry) => entry.phase === "reload" && entry.status === 200 && entry.programId === liveProgramId,
      );
      expect(reloadReceipts.length).toBeGreaterThanOrEqual(1);
      expect(reloadReceipts.length).toBeLessThanOrEqual(6);

      const pruned404ByWindow = new Map<string, number>();
      for (const entry of recorder.windows) {
        if (entry.status === 404 && entry.errorCode === "source_history_not_found") {
          pruned404ByWindow.set(entry.windowId, (pruned404ByWindow.get(entry.windowId) ?? 0) + 1);
        }
      }
      for (const count of pruned404ByWindow.values()) {
        expect(count).toBeLessThanOrEqual(2);
      }

      const evidence = {
        sessionId,
        receiptCountsByPhase: {
          live: recorder.receipts.filter((e) => e.phase === "live").length,
          settled: recorder.receipts.filter((e) => e.phase === "settled").length,
          reload: recorder.receipts.filter((e) => e.phase === "reload").length,
        },
        documentCountsByPhase: {
          live: recorder.documents.filter((e) => e.phase === "live").length,
          settled: recorder.documents.filter((e) => e.phase === "settled").length,
          reload: recorder.documents.filter((e) => e.phase === "reload").length,
        },
        pruned404ByWindow: Object.fromEntries(pruned404ByWindow),
        receiptRevisions,
        documentRevisions: recorder.documents.filter((e) => e.status === 200).map((e) => ({
          phase: e.phase, revision: e.revision, settled: e.settled, rowsLength: e.rowsLength, totalRows: e.totalRows, complete: e.complete,
        })),
      };
      console.log("M10_DESKTOP_EVIDENCE:" + JSON.stringify(evidence));
    } catch (error) {
      const transcript = await apiJson<{ messages: Message[] }>(request, "GET", `/v1/sessions/${sessionId}/messages`).catch(() => undefined);
      await testInfo.attach("m10-desktop-failure", {
        body: JSON.stringify({ transcript, receipts: recorder.receipts, documents: recorder.documents, windows: recorder.windows }, null, 2),
        contentType: "application/json",
      });
      throw error;
    } finally {
      if (!fs.existsSync(releaseFile)) {
        try {
          fs.writeFileSync(releaseFile, "cleanup\n");
        } catch {
          // Gate dir already cleaned up.
        }
      }
      if (callId && !commandSettled) {
        await driver.completed(callId).catch(() => undefined);
      }
      await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Done." }).catch(() => undefined);
      const pending = await apiJson<PendingTurn>(request, "GET", `/harness/llm/pending?session_id=${sessionId}`).catch(() => undefined);
      if (pending?.pending) {
        await apiJson(request, "POST", "/harness/llm/respond", { id: pending.id, content: "Done." }).catch(() => undefined);
      }
      try {
        fs.rmSync(gateDir, { recursive: true, force: true });
      } catch {
        // Project dir already cleaned up.
      }
    }
  });
});
