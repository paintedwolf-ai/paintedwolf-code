import { execFile } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { expect, type APIRequestContext, type Page } from "@playwright/test";
import {
  apiConfig,
  apiJson,
  bootstrapChatSession,
  liveChatStage,
  openNewChatSession,
  openSessionRow,
  sendChatPrompt,
  settledChatSessionId,
  waitHarnessConnected,
  webE2e,
} from "./helpers.ts";

type PendingRestore = {
  staging_dir: string;
  recovery_dir: string;
};

function readPendingRestore(dir: string): PendingRestore {
  const markerPath = path.join(dir, "restore.pending.json");
  const marker = JSON.parse(fs.readFileSync(markerPath, "utf8")) as PendingRestore;
  for (const [kind, candidate] of [
    ["staging", marker.staging_dir],
    ["recovery", marker.recovery_dir],
  ] as const) {
    expect(path.dirname(candidate)).toBe(dir);
    expect(path.basename(candidate)).toMatch(
      new RegExp(`^\\.restore-${kind}-[0-9a-f-]{36}$`),
    );
  }
  return marker;
}

function listZipEntries(bytes: Buffer): string[] {
  // Locate the End of Central Directory record (signature 0x06054b50).
  let eocdOffset = -1;
  const minOffset = Math.max(0, bytes.length - 65_557);
  for (let offset = bytes.length - 22; offset >= minOffset; offset--) {
    if (bytes.readUInt32LE(offset) === 0x06054b50) {
      eocdOffset = offset;
      break;
    }
  }
  expect(eocdOffset, "backup archive missing ZIP EOCD record").toBeGreaterThanOrEqual(0);
  const entryCount = bytes.readUInt16LE(eocdOffset + 10);
  let cursor = bytes.readUInt32LE(eocdOffset + 16);
  const entries: string[] = [];
  for (let i = 0; i < entryCount; i++) {
    expect(bytes.readUInt32LE(cursor), `invalid ZIP central directory header at index ${i}`).toBe(0x02014b50);
    const nameLen = bytes.readUInt16LE(cursor + 28);
    const extraLen = bytes.readUInt16LE(cursor + 30);
    const commentLen = bytes.readUInt16LE(cursor + 32);
    entries.push(bytes.subarray(cursor + 46, cursor + 46 + nameLen).toString("utf8"));
    cursor += 46 + nameLen + extraLen + commentLen;
  }
  return entries;
}

type ExportedTranscriptJson = {
  messages?: Array<{ role?: string; content?: string }>;
};

function expectStructuredTranscriptMessages(
  parsed: ExportedTranscriptJson,
  expectedUserMarker: string,
  absentMarker: string,
) {
  expect(Array.isArray(parsed.messages)).toBe(true);
  const messages = parsed.messages ?? [];
  expect(
    messages.some(
      (msg) => msg.role === "user" && typeof msg.content === "string" && msg.content.includes(expectedUserMarker),
    ),
  ).toBe(true);
  expect(
    messages.some(
      (msg) => typeof msg.content === "string" && msg.content.includes(absentMarker),
    ),
  ).toBe(false);
}

function expectMarkdownUserBody(
  mdContent: string,
  expectedUserMarker: string,
  absentMarker: string,
) {
  const userHeadingIdx = mdContent.indexOf("## You\n");
  expect(userHeadingIdx, "exported Markdown missing user message section").toBeGreaterThan(-1);
  const bodyAfterPreamble = mdContent.slice(userHeadingIdx);
  expect(bodyAfterPreamble).toContain(expectedUserMarker);
  expect(mdContent).not.toContain(absentMarker);
}

async function waitUserMessagePersisted(
  request: APIRequestContext,
  sessionId: string,
  marker: string,
) {
  const { apiUrl, token } = apiConfig();
  await expect
    .poll(async () => {
      const res = await request.get(`${apiUrl}/v1/sessions/${sessionId}/messages`, {
        headers: { Authorization: `Bearer ${token}` },
      });
      if (!res.ok()) return false;
      const body = (await res.json()) as
        | Array<{ role?: string; content?: string }>
        | { messages?: Array<{ role?: string; content?: string }> };
      const messages = Array.isArray(body) ? body : (body.messages ?? []);
      return messages.some(
        (msg) =>
          msg.role === "user" &&
          typeof msg.content === "string" &&
          msg.content.includes(marker),
      );
    }, { timeout: 30_000 })
    .toBe(true);
}

async function verifySessionExports(
  page: Page,
  request: APIRequestContext,
  sessionId: string,
  expectedMarker: string,
  absentMarker: string,
) {
  const { apiUrl, token } = apiConfig();
  for (const format of ["md", "json"] as const) {
    const res = await request.get(
      `${apiUrl}/v1/sessions/${sessionId}/export?format=${format}`,
      { headers: { Authorization: `Bearer ${token}` } },
    );
    expect(res.ok(), await res.text()).toBeTruthy();
    const disposition = res.headers()["content-disposition"] ?? "";
    expect(disposition).toMatch(/filename="/);
    const match = /filename="([^"]+)"/.exec(disposition);
    expect(match?.[1]).toMatch(new RegExp(`\\.${format === "md" ? "md" : "json"}$`));
    const body = await res.text();
    if (format === "md") {
      expectMarkdownUserBody(body, expectedMarker, absentMarker);
    } else {
      const pageJson = JSON.parse(body) as ExportedTranscriptJson;
      expectStructuredTranscriptMessages(pageJson, expectedMarker, absentMarker);
    }
  }

  await liveChatStage(page).getByTestId("session-export-menu-trigger").click();
  const [mdDownload] = await Promise.all([
    page.waitForEvent("download"),
    page.getByTestId("session-export-md").click(),
  ]);
  expect(mdDownload.suggestedFilename()).toMatch(/\.md$/);
  const mdPath = await mdDownload.path();
  expect(mdPath).toBeTruthy();
  expectMarkdownUserBody(fs.readFileSync(mdPath!, "utf8"), expectedMarker, absentMarker);

  await liveChatStage(page).getByTestId("session-export-menu-trigger").click();
  const [jsonDownload] = await Promise.all([
    page.waitForEvent("download"),
    page.getByTestId("session-export-json").click(),
  ]);
  expect(jsonDownload.suggestedFilename()).toMatch(/\.json$/);
  const jsonPath = await jsonDownload.path();
  expect(jsonPath).toBeTruthy();
  const jsonParsed = JSON.parse(fs.readFileSync(jsonPath!, "utf8")) as ExportedTranscriptJson;
  expectStructuredTranscriptMessages(jsonParsed, expectedMarker, absentMarker);
}

async function openDataPanel(page: Page) {
  await page
    .getByTestId("shell-nav-dock")
    .getByRole("button", { name: "Settings" })
    .click();
  await expect(page.getByTestId("settings-view")).toBeVisible({
    timeout: 15_000,
  });
  await page.getByTestId("settings-nav-debug").click();
  await page.getByTestId("advanced-tab-data").click();
  await expect(page.getByTestId("advanced-panel-data")).toBeVisible();
  await expect(page.getByTestId("data-settings-panel")).toBeVisible();
}

webE2e.describe("backup export den", () => {
  webE2e(
    "Data tab explains secret exclusion and stages restore with recovery copy",
    async ({ page, request }) => {
      webE2e.setTimeout(360_000);
      const project = await bootstrapChatSession(page, request);
      const preBackupSessionId = await settledChatSessionId(page);
      expect(preBackupSessionId).toBeTruthy();
      await openDataPanel(page);

      await expect(page.getByTestId("data-backup-secrets-note")).toContainText(
        "Device credentials, MCP connections, and extension setup are excluded",
      );
      await expect(page.getByTestId("data-backup-secrets-note")).not.toContainText(
        /lycaon/i,
      );
      await expect(page.getByTestId("data-backup-now")).toBeVisible();
      await expect(page.getByTestId("data-restore")).toBeVisible();

      const [backupDownload] = await Promise.all([
        page.waitForEvent("download"),
        page.getByTestId("data-backup-now").click(),
      ]);
      expect(backupDownload.suggestedFilename()).toMatch(/\.zip$/);
      const backupPath = await backupDownload.path();
      expect(backupPath).toBeTruthy();
      const bytes = fs.readFileSync(backupPath!);
      expect(bytes.subarray(0, 2).toString("utf8")).toBe("PK");
      const archiveEntries = listZipEntries(bytes);
      expect(archiveEntries).toEqual(expect.arrayContaining(["manifest.json", "store.db"]));

      const { apiUrl, token } = apiConfig();
      const authHeaders = { Authorization: `Bearer ${token}` };
      const intervening = await apiJson<{ id: string }>(
        request!,
        "POST",
        "/v1/sessions",
        { project_id: project.id, posture: "build" },
      );
      const beforeRestoreCheck = await request!.get(
        `${apiUrl}/v1/sessions/${intervening.id}`,
        { headers: authHeaders },
      );
      expect(beforeRestoreCheck.status()).toBe(200);

      const [chooser] = await Promise.all([
        page.waitForEvent("filechooser"),
        page.getByTestId("data-restore").click(),
      ]);
      await chooser.setFiles({
        name: "painted-wolf-backup.zip",
        mimeType: "application/zip",
        buffer: bytes,
      });
      await expect(page.getByTestId("confirm-destructive-dialog")).toBeVisible();
      await expect(page.getByTestId("confirm-destructive-dialog")).toContainText(
        /replace.*data/i,
      );
      const stagedResponse = page.waitForResponse(
        (response) => response.url().endsWith("/v1/backup/restore") &&
          response.request().method() === "POST",
      );
      await page.getByTestId("confirm-destructive-ok").click();
      const response = await stagedResponse;
      expect(response.ok(), await response.text()).toBeTruthy();
      const staged = await response.json() as {
        restart_required: boolean;
        recovery_copy_path: string;
      };
      const dir = path.dirname(staged.recovery_copy_path);
      try {
        expect(staged.restart_required).toBe(true);
        const pending = readPendingRestore(dir);
        expect(pending.recovery_dir).toBe(staged.recovery_copy_path);
        expect(fs.existsSync(path.join(pending.staging_dir, "store.db"))).toBeTruthy();
        await expect(page.getByTestId("data-restore-staged")).toContainText(
          "Restart Painted Wolf Code",
          { timeout: 15_000 },
        );
        await expect(page.getByTestId("data-restore-staged")).toContainText(
          path.basename(pending.recovery_dir),
        );
        const blocked = await request!.get(`${apiUrl}/v1/projects`, {
          headers: authHeaders,
        });
        expect(blocked.status()).toBe(409);
        expect(await blocked.json()).toMatchObject({ code: "backup_restore_pending" });
      } finally {
        const restart = fileURLToPath(new URL("../../scripts/harness/crash-restart.sh", import.meta.url));
        await promisify(execFile)("bash", [restart], { timeout: 300_000 });
      }
      expect(fs.existsSync(path.join(dir, "restore.pending.json"))).toBe(false);
      expect(fs.existsSync(staged.recovery_copy_path)).toBe(true);
      await page.reload();
      await waitHarnessConnected(page);
      const projects = await request!.get(`${apiUrl}/v1/projects`, {
        headers: authHeaders,
      });
      expect(projects.ok(), await projects.text()).toBeTruthy();
      const restoredSession = await request!.get(
        `${apiUrl}/v1/sessions/${preBackupSessionId}`,
        { headers: authHeaders },
      );
      expect(restoredSession.status()).toBe(200);
      const revertedIntervening = await request!.get(
        `${apiUrl}/v1/sessions/${intervening.id}`,
        { headers: authHeaders },
      );
      expect(revertedIntervening.status()).toBe(404);
    },
  );

  webE2e("exports session transcript as Markdown and JSON", async ({
    page,
    request,
  }) => {
    await bootstrapChatSession(page, request);
    const firstMarker = "hello backup export first session";
    const secondMarker = "distinct second session export marker";
    await sendChatPrompt(page, firstMarker);
    await expect(liveChatStage(page).getByTestId("chat-composer")).toBeEnabled({
      timeout: 90_000,
    });
    const firstSessionId = await settledChatSessionId(page);
    expect(firstSessionId).toBeTruthy();
    await waitUserMessagePersisted(request!, firstSessionId, firstMarker);

    const secondSessionId = await openNewChatSession(page);
    expect(secondSessionId).not.toBe(firstSessionId);
    await sendChatPrompt(page, secondMarker);
    await expect(liveChatStage(page).getByTestId("chat-composer")).toBeEnabled({
      timeout: 90_000,
    });
    await waitUserMessagePersisted(request!, secondSessionId, secondMarker);

    await verifySessionExports(
      page,
      request!,
      secondSessionId,
      secondMarker,
      firstMarker,
    );

    await openSessionRow(page, firstSessionId);
    await verifySessionExports(
      page,
      request!,
      firstSessionId,
      firstMarker,
      secondMarker,
    );
  });
});
