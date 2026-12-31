import { expect, type Page } from "@playwright/test";
import {
  apiCreateProjectWithRoot, apiJson, apiSeedSessionTranscript, E2E_FIXTURE_PROJECT,
  e2eUniqueLabel, gotoShell, seedAppState, settledChatSessionId,
  transcriptMessages, modelIndependentWebE2e,
} from "../helpers.ts";

const mask = "[REDACTED]";
const prefix = "Public 雪 on the left ";
const stamped = prefix + mask + " right of the mark. Literal " + mask;
const model = 'Public model example <span class="den-redaction-mark">' + mask + "</span>";

async function checkProjection(page: Page) {
  const stream = page.getByTestId("message-stream");
  const stampedRow = stream.getByTestId("transcript-article-user").filter({ hasText: prefix });
  await expect(stampedRow).toContainText(stamped);
  await expect(stampedRow.locator(".den-redaction-mark")).toHaveCount(1);
  const painted = stampedRow.locator(".den-redaction-mark");
  await expect(painted).toHaveText(mask);
  await expect(painted).toHaveAttribute("data-tip", /fixture/i);
  const modelRow = stream.getByText("Public model example", { exact: false }).last();
  await expect(modelRow).toContainText(mask);
  await expect(stream.locator(".den-redaction-mark")).toHaveCount(1);
}

modelIndependentWebE2e("live and reloaded transcript preserve host-stamped spans beside literal model markup", async ({ page, request }) => {
  const project = await apiCreateProjectWithRoot(request, E2E_FIXTURE_PROJECT, e2eUniqueLabel("Provenance"));
  const { id: session } = await apiJson<{ id: string }>(request, "POST", "/v1/sessions", {
    project_id: project.id, posture: "build",
  });
  await seedAppState(page, { lastActiveProjectId: project.id });
  await gotoShell(page);
  const row = page.locator(`[data-testid="focused-session-list"] [data-session-id="${session}"]`);
  await row.click();
  await expect.poll(() => settledChatSessionId(page)).toBe(session);
  await apiSeedSessionTranscript(request, session, transcriptMessages([
    {
      id: crypto.randomUUID(), role: "user", seq: 1, ord: 1, content: stamped,
      host_secret_redaction: { spans: [{
        field: "content", start: Array.from(prefix).length, length: mask.length, kind: "secret",
        source: "shape_rule", rule_id: "qualification.example", rule_title: "Fixture marker",
      }] },
    },
    { id: crypto.randomUUID(), role: "assistant", seq: 2, ord: 2, content: model },
  ]));
  await checkProjection(page);
  await page.reload();
  await expect.poll(() => settledChatSessionId(page)).toBe(session);
  await checkProjection(page);
});

modelIndependentWebE2e("a historical host notice opens, copies and reloads as its projected answer", async ({ page, request }) => {
  const project = await apiCreateProjectWithRoot(request, E2E_FIXTURE_PROJECT, e2eUniqueLabel("Historical notice"));
  const { id: session } = await apiJson<{ id: string }>(request, "POST", "/v1/sessions", {
    project_id: project.id, posture: "build",
  });
  const raw = "output_token_limit: 4096";
  const clean = "I couldn’t confirm the result of that step.";
  const user = transcriptMessages([{ id: crypto.randomUUID(), role: "user", content: raw, ord: 1, seq: 1 }])[0]!;
  await apiSeedSessionTranscript(request, session, [user, {
    id: crypto.randomUUID(), role: "assistant", visibility: "transcript", content: raw,
    origin: "host", authority: "system", trust_tier: "trusted", ord: 2, seq: 2, created_at: user.created_at,
    content_parts: [{ content: raw, source: "output_truncated", origin: "host", authority: "none", trust_tier: "trusted" }],
  }]);
  await seedAppState(page, { lastActiveProjectId: project.id });
  await gotoShell(page);
  await page.locator(`[data-testid="focused-session-list"] [data-session-id="${session}"]`).click();
  const answer = page.getByTestId("transcript-article-assistant");
  await expect(answer).toContainText(clean);
  await expect(answer).not.toContainText(raw);
  await expect(page.getByTestId("transcript-article-user")).toContainText(raw);
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"]);
  await answer.hover();
  await answer.getByTestId("bubble-copy").click();
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(clean);
  await page.reload();
  await expect(answer).toContainText(clean);
  await expect(answer).not.toContainText(raw);
});
