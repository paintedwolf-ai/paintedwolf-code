import { randomUUID } from "node:crypto";
import { expect, test, type APIRequestContext } from "@playwright/test";
import { managedSecretId } from "../src/api/managed-secret-reference.ts";
import type { ApprovalGrantsResponse, ApprovalSecretDestinationKind, ApprovalSecretSurface, CheckpointEvent, CheckpointListResponse, ManagedSecret, ManagedSecretUseList } from "../src/api/types.ts";
import { APPROVAL_SECRET_DESTINATION_KIND, APPROVAL_SECRET_SURFACE } from "../src/api/vocab.generated.ts";
import {
  activateProject, apiConfig, apiFindHarnessProject, apiPostPrompt, fillSolidControl,
  liveChatStage, openNewChatSession,
  settledChatSessionId, waitHarnessConnected, webE2e,
} from "./helpers.ts";
import { startSecretService } from "./secret-service-fixture.ts";
import { manualHarnessTools, shellWord } from "./manual-harness-tools.ts";

/** Only a pending checkpoint for this call can authorize its next step. */
async function nextReview(request: APIRequestContext, sessionId: string, callId: string) {
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  let review: CheckpointEvent | undefined;
  await expect.poll(async () => {
    const checkpoints = await request.get(`${apiUrl}/v1/sessions/${sessionId}/checkpoints`, { headers });
    expect(checkpoints.ok(), await checkpoints.text()).toBeTruthy();
    const { checkpoints: pending } = await checkpoints.json() as CheckpointListResponse;
    review = pending.find((item) => item.status === "pending" && item.tool_approval?.tool_call_id === callId);
    if (review) return true;
    const messages = await request.get(`${apiUrl}/v1/sessions/${sessionId}/messages`, { headers });
    expect(messages.ok(), await messages.text()).toBeTruthy();
    const { messages: rows } = await messages.json() as { messages: Array<{ tool_result?: { tool_call_id?: string } }> };
    return rows.some((message) => message.tool_result?.tool_call_id === callId);
  }, { timeout: 45_000 }).toBe(true);
  return review;
}

webE2e("managed service approval shows recipients and a stable chat primary", async ({ page, request }) => {
  await page.goto("/");
  await waitHarnessConnected(page);
  const project = await apiFindHarnessProject(request);
  await activateProject(page, project.id);
  const sessionId = await openNewChatSession(page);
  const { apiUrl, token } = apiConfig();
  const injected = await request.post(`${apiUrl}/harness/checkpoints/tool_approval`, {
    headers: { Authorization: `Bearer ${token}` },
    data: {
      session_id: sessionId, command: "configure-service --password <protected>",
      secret: {
        surface: APPROVAL_SECRET_SURFACE.COMMAND satisfies ApprovalSecretSurface, destination: "Processes in this chat with mediated network access",
        managed: true, names: ["Service password"],
        recipients: [
          {
            id: "process",
            label: "Processes in this chat with mediated network access",
            surface: APPROVAL_SECRET_SURFACE.COMMAND satisfies ApprovalSecretSurface,
            kind: APPROVAL_SECRET_DESTINATION_KIND.PROCESS satisfies ApprovalSecretDestinationKind,
          },
          {
            id: "service",
            label: "http://127.0.0.1:8080",
            surface: APPROVAL_SECRET_SURFACE.HTTP_REQUEST satisfies ApprovalSecretSurface,
            kind: APPROVAL_SECRET_DESTINATION_KIND.SERVICE satisfies ApprovalSecretDestinationKind,
          },
        ],
      },
    },
  });
  expect(injected.ok(), await injected.text()).toBeTruthy();
  const { checkpoint_id: checkpointId } = await injected.json() as { checkpoint_id: string };
  const card = () => liveChatStage(page).locator(`[data-testid="tool-approval-card"][data-checkpoint-id="${checkpointId}"]`);
  await expect(card()).toBeVisible({ timeout: 30_000 });
  await expect(card().getByTestId("approval-secret-names")).toContainText("Service password");
  await expect(card().getByTestId("approval-location-destination")).toHaveText([
    "Processes in this chat with mediated network access", "http://127.0.0.1:8080",
  ]);
  await expect(card().getByTestId("approval-approve-primary")).toContainText("Send for this chat");
  await page.reload();
  await waitHarnessConnected(page);
  await expect(card()).toBeVisible({ timeout: 30_000 });
  await expect(card().getByTestId("approval-approve-primary")).toContainText("Send for this chat");
  await expect(page.getByTestId("shell-workspace-veil")).toHaveAttribute("aria-hidden", "true", { timeout: 30_000 });
  await card().screenshot({ path: "/tmp/secret-service-approval.png", animations: "disabled" });
  await card().getByTestId("approval-approve-primary").click();
  await expect(card()).toHaveCount(0);
});

webE2e("managed service setup approval covers live requests until revoked", async ({ page, request }) => {
  test.setTimeout(300_000);
  page.setDefaultTimeout(15_000);
  const service = await startSecretService();
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  let sessionId = "";
  const browserErrors: string[] = [];
  page.on("pageerror", (error) => browserErrors.push(error.message));
  page.on("console", (message) => {
    if (message.type() === "error") browserErrors.push(message.text());
  });
  try {
    await page.goto("/");
    await waitHarnessConnected(page);
    const project = await apiFindHarnessProject(request);
    await activateProject(page, project.id);
    sessionId = await openNewChatSession(page);
    const posture = await request.patch(`${apiUrl}/v1/settings/approvals`, {
      headers, data: { approval_posture: "balanced" },
    });
    expect(posture.ok(), await posture.text()).toBeTruthy();
    const name = `Live service password ${randomUUID().slice(0, 8)}`;
    const manual = await request.post(`${apiUrl}/harness/llm/auto`, { headers, data: { enabled: false } });
    expect(manual.ok(), await manual.text()).toBeTruthy();
    const prompt = await apiPostPrompt(request, sessionId, { text: "Configure the local test service and verify authenticated requests." });
    expect(prompt.ok(), await prompt.text()).toBeTruthy();
    const driver = manualHarnessTools(request, sessionId);
    await driver.loadTools("secret_generate", "update_progress");
    await driver.completed(await driver.invoke("update_progress", {
      replace: [
        { label: "Configure the service" },
        { label: "Verify authenticated requests" },
      ],
    }));
    // A person-held value needs desktop presence; a project-scoped generated value asks through the ordinary card.
    await driver.completed(await driver.invoke("secret_generate", {
      name, purpose: "Live service verification", scope: "project", format: "alphanumeric",
    }));
    const listed = await request.get(`${apiUrl}/v1/projects/${project.id}/secrets`, { headers });
    expect(listed.ok(), await listed.text()).toBeTruthy();
    const secret = (await listed.json() as { secrets: ManagedSecret[] }).secrets.find((entry) => entry.name === name);
    expect(secret).toMatchObject({ origin: "generated", scope: "project" });
    const secretId = managedSecretId(secret!.reference);
    expect(secretId).toBeTruthy();
    const capability = { loopback_connect: { ports: [service.port] } };
    const python = [
      "import http.client, os",
      `connection = http.client.HTTPConnection("127.0.0.1", ${service.port})`,
      'connection.request("POST", "/configure", os.environ["SERVICE_PASSWORD"])',
      "assert connection.getresponse().status == 204",
      'print("service configured")',
    ].join("; ");
    // The reference sits in an environment value slot, which the host resolves for the process alone.
    const setup = await driver.invoke("command", {
      command: `SERVICE_PASSWORD=${shellWord(secret!.reference)} /usr/bin/python3 -c ${shellWord(python)}`, cwd: ".",
      secret_use: { services: [service.origin] }, capability_request: capability,
    });
    const cards = () => liveChatStage(page).getByTestId("tool-approval-card");
    const reviewed = new Set<string>();
    for (;;) {
      const checkpoint = await nextReview(request, sessionId, setup);
      if (!checkpoint) break;
      const plan = checkpoint.tool_approval!.plan;
      const card = liveChatStage(page).locator(`[data-testid="tool-approval-card"][data-checkpoint-id="${checkpoint.id}"]`);
      await expect(card).toBeVisible();
      const primary = card.getByTestId("approval-approve-primary");
      const kind = plan.subject.kind;
      expect(reviewed.has(kind)).toBe(false);
      if (kind === "local_port") {
        expect(plan.subject.targets).toMatchObject([{
          kind: "local_port", details: { port: service.port, connect: true, listen: false },
        }]);
        await expect(card.getByTestId("approval-secret-names")).toHaveCount(0);
        await expect(card).toContainText(String(service.port));
        await expect(primary).toContainText("Allow for this chat");
      } else if (kind === "secret") {
        await expect(card.getByTestId("approval-secret-names")).toContainText(name);
        await expect(card.getByTestId("approval-location-destination")).toContainText([
          "processes in this chat with mediated network access",
          service.origin,
        ]);
        await expect(primary).toContainText("Send for this chat");
        await expect(page.getByTestId("shell-workspace-veil")).toHaveAttribute("aria-hidden", "true", { timeout: 30_000 });
        await card.screenshot({ path: "/tmp/secret-service-live-approval.png", animations: "disabled" });
      } else {
        expect(plan.presentation.gate).toBe("unobserved_channel");
        await expect(card.getByTestId("approval-secret-names")).toHaveCount(0);
      }
      expect(service.configured()).toBe(false);
      reviewed.add(kind);
      await primary.click();
      await expect(card).toHaveCount(0);
    }
    expect(reviewed.has("local_port")).toBe(true);
    expect(reviewed.has("secret")).toBe(true);
    const setupOutput = await driver.completed(setup);
    const setupResult = JSON.parse(setupOutput.slice(setupOutput.indexOf("{"))) as { status: number; stdout: string; stderr?: string };
    expect(setupResult.status, setupResult.stderr).toBe(0);
    expect(setupResult.stdout).toContain("service configured");
    expect(service.configured()).toBe(true);
    await expect(cards()).toHaveCount(0);
    await expect(page.locator("body")).not.toContainText(service.password());

    const fetchData = {
      command: `curl -sS -u ${shellWord(`test:${secret!.reference}`)} ${shellWord(`${service.origin}/data`)}`,
      secret_use: { services: [service.origin] }, capability_request: capability,
    };
    for (let index = 0; index < 3; index++) {
      const call = await driver.invoke("command", fetchData);
      expect(await driver.completed(call)).toContain("authenticated");
      expect(service.authenticatedRequests()).toBe(index + 1);
      await expect(cards()).toHaveCount(0);
    }

    const grantsResponse = await request.get(`${apiUrl}/v1/approval-grants`, { headers });
    expect(grantsResponse.ok(), await grantsResponse.text()).toBeTruthy();
    const { grants } = await grantsResponse.json() as ApprovalGrantsResponse;
    expect(grants.filter((item) => item.chat_session_id === sessionId && item.category === "local_port")).toHaveLength(1);
    const grant = grants.find(
      (item) =>
        item.chat_session_id === sessionId &&
        item.subject.targets.some((target) => target.kind === "secret" && target.label === name),
    );
    expect(grant).toBeTruthy();
    await page.getByRole("button", { name: "Settings", exact: true }).click({ timeout: 15_000 });
    await expect(page.getByTestId("settings-view")).toBeVisible();
    await page.getByTestId("settings-nav-approvals").click();
    await page.getByTestId("approvals-tab-saved").click();
    await fillSolidControl(page.getByTestId("saved-approvals-search"), name);
    const row = page.locator(`[data-testid="saved-approvals-row"][data-grant-id="${grant!.id}"]`);
    await expect(row).toContainText(service.origin);
    const revoked = page.waitForResponse((response) => response.url().endsWith("/v1/approval-grants/revoke"));
    await row.getByTestId("saved-approvals-revoke").click();
    expect((await revoked).status()).toBe(200);
    await expect(row).toHaveCount(0);
    await page.getByTestId("settings-stage-close").click();
    expect(await settledChatSessionId(page)).toBe(sessionId);

    const next = await driver.invoke("command", fetchData);
    const renewed = await nextReview(request, sessionId, next);
    expect(renewed?.tool_approval?.plan.subject.kind).toBe("secret");
    await expect(cards()).toHaveAttribute("data-checkpoint-id", renewed!.id);
    await expect(cards()).toHaveCount(1, { timeout: 30_000 });
    await expect(cards().getByTestId("approval-secret-names")).toContainText(name);
    await expect(cards().getByTestId("approval-approve-primary")).toContainText("Send for this chat");
    expect(service.authenticatedRequests()).toBe(3);
    await expect(page.getByTestId("shell-workspace-veil")).toHaveAttribute("aria-hidden", "true", { timeout: 30_000 });
    await cards().screenshot({ path: "/tmp/secret-service-live-revoked.png", animations: "disabled" });
    await cards().getByTestId("approval-approve-primary").click();
    expect(await driver.completed(next)).toContain("authenticated");
    expect(service.authenticatedRequests()).toBe(4);
    await expect(page.locator("body")).not.toContainText(service.password());
    const usesResponse = await request.get(`${apiUrl}/v1/projects/${project.id}/secrets/${secretId}/uses`, { headers });
    expect(usesResponse.ok(), await usesResponse.text()).toBeTruthy();
    const uses = await usesResponse.json() as ManagedSecretUseList;
    expect(uses.uses.filter((use) => use.delivery === "handed_off")).toHaveLength(5);
  } catch (error) {
    await test.info().attach("service-browser-errors", {
      body: browserErrors.join("\n"), contentType: "text/plain",
    });
    if (sessionId) {
      const messages = await request.get(`${apiUrl}/v1/sessions/${sessionId}/messages`, { headers }).catch(() => undefined);
      if (messages) {
        await test.info().attach("service-tool-results", { body: await messages.body(), contentType: "application/json" });
      }
    }
    if (browserErrors.length) {
      const detail = error instanceof Error ? error.stack : String(error);
      throw new Error([...browserErrors.slice(0, 8), detail].join("\n"));
    }
    throw error;
  } finally {
    try {
      // A test timeout can close the request context before cleanup.
      await request.post(`${apiUrl}/harness/llm/auto`, { headers, data: { enabled: true } }).catch(() => undefined);
    } finally {
      await service.close();
    }
  }
});
