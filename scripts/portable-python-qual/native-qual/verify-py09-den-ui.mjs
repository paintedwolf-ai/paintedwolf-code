#!/usr/bin/env node
/**
 * Drives the real lycaon-den SolidJS UI in headless Chromium via Playwright
 * against a restarted (reopened) `pw serve` sidecar, verifying:
 *   1. Den view renders the reopened session's native Python activity & output.
 *   2. Files view renders and opens `py09-den-witness.txt` with its settled content.
 * Captures screenshots and full rendered DOM text for both views.
 */
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

export function hasReopenedActivity(denText, executionId = "") {
  return (
    denText.includes("PY09 witness completed") ||
    denText.includes("PY09_RETAINED_STDOUT_BEGIN") ||
    (Boolean(executionId) && denText.includes(executionId))
  );
}

function arg(name) {
  const idx = process.argv.indexOf(name);
  if (idx === -1 || idx + 1 >= process.argv.length) {
    throw new Error(`missing required arg ${name}`);
  }
  return process.argv[idx + 1];
}

async function main() {
const require = createRequire(path.join(process.cwd(), "package.json"));
const { chromium } = require("@playwright/test");

const uiUrl = arg("--ui-url");
const projectId = arg("--project-id");
const sessionId = arg("--session-id");
const executionId = arg("--execution-id");
const outDir = arg("--out-dir");

const browser = await chromium.launch({ headless: true });
try {
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const page = await context.newPage();

  // Seed onboarding complete + workspace layout ("files-and-chat") using the exact APP_STATE_STORAGE_SLICE_PREFIX.
  await page.addInitScript(({ pid, sid }) => {
    const prefix = "paintedwolf.app-state.v1.";
    localStorage.setItem(
      prefix + encodeURIComponent("onboarding"),
      JSON.stringify({ completedSetupRevision: 2, completedLocalModelStepRevision: 2 }),
    );
    localStorage.setItem(prefix + encodeURIComponent("firstTimeTips"), JSON.stringify({ enabled: false }));
    localStorage.setItem(
      prefix + encodeURIComponent("navigation"),
      JSON.stringify({ activeProjectId: pid, activeSessionId: sid }),
    );
  }, { pid: projectId, sid: sessionId });

  await page.goto(uiUrl, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await page.waitForFunction(() => document.body.innerText.trim().length > 20, undefined, { timeout: 30_000 });
  await page.waitForTimeout(2000);

  // Dismiss 2-step welcome wizard if shown, choosing "Files and chat" so both Files & Den are open.
  for (let step = 0; step < 5; step += 1) {
    const txt = await page.locator("body").innerText();
    if (txt.includes("How do you want to work?")) {
      const filesAndChat = page.locator("button, [role='radio'], label").filter({ hasText: /Files and chat/i }).first();
      if (await filesAndChat.count()) {
        await filesAndChat.click({ timeout: 5_000 }).catch(() => {});
        await page.waitForTimeout(400);
      }
      const cont = page.getByRole("button", { name: /^Continue$/i }).first();
      if (await cont.count()) {
        await cont.click({ timeout: 5_000 }).catch(() => {});
        await page.waitForTimeout(1500);
        continue;
      }
    }
    const skipOrDone = page.getByRole("button", {
      name: /^(Skip|Skip for now|Not now|Continue|Done|Finish|Get started|Start working|Open workspace)$/i,
    }).first();
    if (await skipOrDone.count() && (txt.includes("2 / 2") || txt.includes("1 / 2") || txt.includes("Local model") || txt.includes("Welcome"))) {
      await skipOrDone.click({ timeout: 5_000 }).catch(() => {});
      await page.waitForTimeout(1500);
      continue;
    }
    break;
  }

  // Wait up to 45s for "py09-den-reopen" to appear, stepping past any welcome wizard that mounts late.
  const projText = page.getByText("py09-den-reopen", { exact: true }).first();
  const waitDeadline = Date.now() + 45_000;
  while (Date.now() < waitDeadline) {
    if (await projText.isVisible().catch(() => false)) {
      break;
    }
    const txt = await page.locator("body").innerText().catch(() => "");
    if (txt.includes("How do you want to work?")) {
      const filesAndChat = page.locator("button, [role='radio'], label").filter({ hasText: /Files and chat/i }).first();
      if (await filesAndChat.count()) {
        await filesAndChat.click({ timeout: 3_000 }).catch(() => {});
      }
      const cont = page.getByRole("button", { name: /^Continue$/i }).first();
      if (await cont.count()) {
        await cont.click({ timeout: 3_000 }).catch(() => {});
      }
    } else if (txt.includes("2 / 2") || txt.includes("1 / 2") || txt.includes("Local model")) {
      const skip = page.getByRole("button", { name: /^(Skip|Skip for now|Not now|Continue|Done|Finish|Get started|Start working|Open workspace)$/i }).first();
      if (await skip.count()) {
        await skip.click({ timeout: 3_000 }).catch(() => {});
      }
    }
    await page.waitForTimeout(1000);
  }
  if (!(await projText.isVisible().catch(() => false))) {
    const dbg = await page.locator("body").innerText().catch(() => "");
    fs.writeFileSync(path.join(outDir, "timeout-dom-debug.txt"), dbg, "utf-8");
    throw new Error(`py09-den-reopen never became visible; DOM head: ${dbg.slice(0, 400)}`);
  }
  const bodyBeforeProj = await page.locator("body").innerText();
  if (!bodyBeforeProj.includes("All chats")) {
    await projText.click({ timeout: 10_000 });
    await page.waitForTimeout(3000);
  }

  // Click the reopened Finished chat in the Chats list (clicking a project defaults to a fresh "Created" chat).
  const finishedChat = page.locator("button, a, [role='button'], [role='treeitem'], li").filter({
    hasText: /Finished/i,
  }).first();
  if (await finishedChat.count()) {
    await finishedChat.click({ timeout: 10_000 }).catch(() => {});
    await page.waitForTimeout(3000);
  } else {
    const sessItem = page.locator("button, a, [role='button'], [role='treeitem'], li").filter({
      hasText: /Run py09_witness|PY09 witness|py09_witness/i,
    }).first();
    if (await sessItem.count()) {
      await sessItem.click({ timeout: 10_000 }).catch(() => {});
      await page.waitForTimeout(3000);
    }
  }

  // Wait up to 20s for the reopened session's Python activity to render in Den.
  const denDeadline = Date.now() + 20_000;
  let denText = "";
  while (Date.now() < denDeadline) {
    denText = await page.locator("body").innerText();
    if (hasReopenedActivity(denText, executionId)) {
      break;
    }
    await page.waitForTimeout(1000);
  }
  await page.screenshot({ path: path.join(outDir, "den-reopened-session.png"), fullPage: true });
  fs.writeFileSync(path.join(outDir, "den-reopened-dom.txt"), denText, "utf-8");

  const denHasActivity = hasReopenedActivity(denText, executionId);

  // Switch to Files surface using the exact data-testid="project-files-entry" (or fallback).
  const filesEntry = page.getByTestId("project-files-entry").first();
  if (await filesEntry.count()) {
    await filesEntry.click({ timeout: 10_000 }).catch(() => {});
    await page.waitForTimeout(2500);
  } else {
    const filesNav = page.locator("button, a, [role='tab'], [role='button']").filter({
      hasText: /^Files$/i,
    }).first();
    if (await filesNav.count()) {
      await filesNav.click({ timeout: 10_000 }).catch(() => {});
      await page.waitForTimeout(2500);
    }
  }

  const fileRow = page.locator('[data-testid="files-tree-file"][data-path="py09-den-witness.txt"]').first();
  await fileRow.waitFor({ state: "visible", timeout: 15_000 }).catch(() => {});
  if (await fileRow.count()) {
    await fileRow.click({ timeout: 10_000 }).catch(() => {});
    await page.waitForTimeout(2500);
  } else {
    const fallbackRow = page.getByText("py09-den-witness.txt", { exact: true }).first();
    if (await fallbackRow.count()) {
      await fallbackRow.click({ timeout: 10_000 }).catch(() => {});
      await page.waitForTimeout(2500);
    }
  }

  const filesText = await page.locator("body").innerText();
  await page.screenshot({ path: path.join(outDir, "files-reopened-artifact.png"), fullPage: true });
  fs.writeFileSync(path.join(outDir, "files-reopened-dom.txt"), filesText, "utf-8");

  const filesHasArtifactName = filesText.includes("py09-den-witness.txt");
  const filesHasArtifactContent = filesText.includes("PY09_DEN_WITNESS_OK_NATIVE_AOT");

  const verdict = {
    ui_runtime: "lycaon-den SolidJS web UI rendered in headless Chromium via Playwright against reopened pw serve sidecar",
    den_reopened_has_python_activity: denHasActivity,
    den_screenshot: "den-reopened-session.png",
    den_dom_file: "den-reopened-dom.txt",
    files_reopened_has_artifact_name: filesHasArtifactName,
    files_reopened_has_artifact_content: filesHasArtifactContent,
    files_screenshot: "files-reopened-artifact.png",
    files_dom_file: "files-reopened-dom.txt",
  };
  fs.writeFileSync(path.join(outDir, "ui-reopen-verdict.json"), JSON.stringify(verdict, null, 2) + "\n", "utf-8");
  console.log("UI_REOPEN_VERDICT:", JSON.stringify(verdict));

  if (!denHasActivity || !filesHasArtifactName) {
    process.exitCode = 1;
  }
} finally {
  await browser.close();
}
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) {
  await main();
}
