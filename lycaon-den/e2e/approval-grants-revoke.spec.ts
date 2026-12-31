import { expect, test } from "@playwright/test";
import {
  activateProject,
  apiConfig,
  apiFindHarnessProject,
  fillSolidControl,
  liveChatStage,
  openNewChatSession,
  waitHarnessConnected,
  webE2e,
} from "./helpers.ts";
import { harnessSocketPath, listenHarnessSocket } from "./fixtures/harness-socket.ts";

let socketPath = "";
let survivorSocketPath = "";
let closeSocket: (() => Promise<void>) | undefined;
let closeSurvivorSocket: (() => Promise<void>) | undefined;

webE2e.beforeAll(async () => {
  socketPath = harnessSocketPath("grants.sock");
  survivorSocketPath = harnessSocketPath("grants-survivor.sock");
  closeSocket = await listenHarnessSocket(socketPath);
  closeSurvivorSocket = await listenHarnessSocket(survivorSocketPath);
});
webE2e.afterAll(async () => {
  await closeSocket?.();
  await closeSurvivorSocket?.();
});

async function readGrantIdForPattern(
  request: import("@playwright/test").APIRequestContext,
  apiUrl: string,
  auth: Record<string, string>,
  pattern: string,
  sessionId: string,
): Promise<{ ok: boolean; status: number; grantId: string }> {
  const res = await request.get(`${apiUrl}/v1/approval-grants`, {
    headers: auth,
  });
  if (!res.ok()) {
    return { ok: false, status: res.status(), grantId: "" };
  }
  const body = (await res.json()) as {
    grants: Array<{ id: string; subject?: { title?: string; targets?: Array<{ label?: string }> }; chat_session_id?: string }>;
  };
  const grantId = body.grants.find(
    (grant) =>
      (grant.subject?.title === pattern ||
        (grant.subject?.targets ?? []).some((t) => t.label === pattern)) &&
      grant.chat_session_id === sessionId,
  )?.id ?? "";
  return { ok: true, status: res.status(), grantId };
}

webE2e(
  "den:harness — host-offered chat lease can be revoked from Saved approvals",
  async ({ page, request }) => {
    test.setTimeout(180_000);

    await page.goto("/");
    await waitHarnessConnected(page);
    const project = await apiFindHarnessProject(request);
    const { apiUrl, token } = apiConfig();
    const auth = { Authorization: `Bearer ${token}` };

    await activateProject(page, project.id);
    await openNewChatSession(page);
    const stage = liveChatStage(page);
    await expect(stage.getByTestId("chat-composer")).toBeVisible({ timeout: 90_000 });
    const sessionId =
      (await stage.getByTestId("chat-stream").getAttribute("data-session-id"))?.trim() ?? "";
    expect(sessionId).toBeTruthy();

    const approveSocketGrant = async (targetPath: string, command: string) => {
      const inject = await request.post(
        `${apiUrl}/harness/checkpoints/tool_approval`,
        {
          headers: { ...auth, "Content-Type": "application/json" },
          data: {
            session_id: sessionId,
            command,
            approved_path: targetPath,
            resolved_path: targetPath,
          },
        },
      );
      expect(inject.ok(), await inject.text()).toBeTruthy();

      const card = stage.getByTestId("tool-approval-card");
      await expect(card).toBeVisible({ timeout: 60_000 });
      await expect(card.getByTestId("approval-approve-primary")).toContainText(
        "Allow for this chat",
      );
      await card.getByTestId("approval-approve-primary").click();

      let id = "";
      await expect
        .poll(async () => {
          const result = await readGrantIdForPattern(
            request,
            apiUrl,
            auth,
            targetPath,
            sessionId,
          );
          expect(result.ok, `GET /v1/approval-grants returned ${result.status}`).toBe(true);
          id = result.grantId;
          return id;
        }, { timeout: 30_000 })
        .toBeTruthy();
      await expect(card).toHaveCount(0, { timeout: 30_000 });
      return id;
    };

    const grantId = await approveSocketGrant(socketPath, "install helper");
    const survivorGrantId = await approveSocketGrant(
      survivorSocketPath,
      "inspect helper",
    );

    await page.evaluate(async () => {
      await (
        window as unknown as { __harness: { openSettings(): Promise<unknown> } }
      ).__harness.openSettings();
    });
    await expect(page.getByTestId("settings-view")).toBeVisible({ timeout: 15_000 });
    await page.getByTestId("settings-nav-approvals").click();
    await page.getByTestId("approvals-tab-saved").click();
    await expect(page.getByTestId("saved-approvals-panel")).toBeVisible();
    await fillSolidControl(page.getByTestId("saved-approvals-search"), socketPath);

    const row = page.locator(
      `[data-testid="saved-approvals-row"][data-grant-id="${grantId}"]`,
    );
    await expect(row).toBeVisible({ timeout: 30_000 });

    const revokeRequests: Array<{ ids?: string[] }> = [];
    const onRequest = (req: import("@playwright/test").Request) => {
      if (
        req.method() === "POST" &&
        req.url().includes("/v1/approval-grants/revoke")
      ) {
        revokeRequests.push((req.postDataJSON() as { ids?: string[] }) ?? {});
      }
    };
    page.on("request", onRequest);
    try {
      await row.getByTestId("saved-approvals-revoke").click();
      const confirm = page.getByRole("alertdialog", {
        name: "Revoke local service access?",
      });
      await expect(confirm).toBeVisible();
      expect(revokeRequests).toEqual([]);

      await confirm.getByTestId("confirm-destructive-cancel").click();
      await expect(confirm).toBeHidden();
      expect(revokeRequests).toEqual([]);
      await expect(row).toBeVisible();
      expect(
        await readGrantIdForPattern(request, apiUrl, auth, socketPath, sessionId),
      ).toEqual({ ok: true, status: 200, grantId });

      await row.getByTestId("saved-approvals-revoke").click();
      await expect(confirm).toBeVisible();
      expect(revokeRequests).toEqual([]);

      const revoked = page.waitForResponse(
        (response) =>
          response.url().includes("/v1/approval-grants/revoke") &&
          response.request().method() === "POST",
      );
      await confirm.getByRole("button", { name: "Revoke", exact: true }).click();
      const revokeResponse = await revoked;
      expect(revokeResponse.status()).toBe(200);
      expect(revokeResponse.request().postDataJSON()).toEqual({ ids: [grantId] });
      const revokeBody = (await revokeResponse.json()) as {
        results?: Array<{ id?: string; revoked?: boolean }>;
      };
      expect(revokeBody.results).toEqual([
        expect.objectContaining({ id: grantId, revoked: true }),
      ]);
      expect(revokeRequests).toEqual([{ ids: [grantId] }]);
    } finally {
      page.off("request", onRequest);
    }

    await expect
      .poll(() =>
        readGrantIdForPattern(request, apiUrl, auth, socketPath, sessionId),
      )
      .toEqual({ ok: true, status: 200, grantId: "" });
    await expect(row).toHaveCount(0);
    expect(
      await readGrantIdForPattern(
        request,
        apiUrl,
        auth,
        survivorSocketPath,
        sessionId,
      ),
    ).toEqual({ ok: true, status: 200, grantId: survivorGrantId });
  },
);
