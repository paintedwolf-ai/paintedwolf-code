import { expect, type Page, type Response } from "@playwright/test";
import type {
  CostSummary,
  Error as WireError,
  SettingsLimitsResponse,
  SettingsPricingResponse,
} from "../src/api/types.ts";
import type { NoticeScope } from "../src/notices/notice-scope.ts";
import {
  apiConfig,
  apiJson,
  bootstrapChatSession,
  liveChatStage,
  settledChatSessionId,
  webE2e,
} from "./helpers.ts";

type HarnessWindow = {
  __harness?: {
    state(): { sessionId?: string | null };
    publishNotice(
      input: { code?: string; title?: string; message: string },
      scope?: NoticeScope,
    ): { ok?: boolean; error?: string };
    click(testidOrSelector: string): Promise<{ ok?: boolean; error?: string }>;
  };
};

async function updateSpendCeiling(
  request: NonNullable<Parameters<typeof bootstrapChatSession>[1]>,
  body: { session_spend_ceiling_usd: number; spend_ceiling_enabled: boolean },
  projectId?: string,
) {
  const { apiUrl, token } = apiConfig();
  const query = projectId ? `?project_id=${encodeURIComponent(projectId)}` : "";
  const updateRes = await request.patch(`${apiUrl}/v1/settings/limits${query}`, {
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    data: {
      session_spend_ceiling_nano_usd: Math.round(body.session_spend_ceiling_usd * 1_000_000_000),
      spend_ceiling_enabled: body.spend_ceiling_enabled,
    },
  });
  expect(updateRes.ok(), await updateRes.text()).toBeTruthy();
}

async function enableCostTracking(
  request: NonNullable<Parameters<typeof bootstrapChatSession>[1]>,
) {
  const { apiUrl, token } = apiConfig();
  const response = await request.patch(`${apiUrl}/v1/settings/pricing`, {
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    data: {
      cost_tracking_enabled: true,
      sources: [
        { id: "models-dev", enabled: true },
        { id: "litellm", enabled: false },
        { id: "ai-pricing-fyi", enabled: false },
      ],
    },
  });
  expect(response.ok(), await response.text()).toBeTruthy();
}

async function captureDeviceSpendSettings(
  request: NonNullable<Parameters<typeof bootstrapChatSession>[1]>,
) {
  const [limits, pricing] = await Promise.all([
    apiJson<SettingsLimitsResponse>(request, "GET", "/v1/settings/limits"),
    apiJson<SettingsPricingResponse>(request, "GET", "/v1/settings/pricing"),
  ]);
  const expectedLimits = {
    session_spend_ceiling_nano_usd: limits.session_spend_ceiling_nano_usd ?? null,
    spend_ceiling_enabled: limits.spend_ceiling_enabled ?? false,
  };
  const expectedEnabledSources = pricing.sources
    .filter((s) => s.enabled)
    .map((s) => s.id)
    .sort();
  return async () => {
    const { apiUrl, token } = apiConfig();
    const headers = {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    };
    const errors: string[] = [];

    // Attempt both device restores independently so one failure never skips the other.
    try {
      const limitsRes = await request.patch(`${apiUrl}/v1/settings/limits`, {
        headers,
        data: expectedLimits,
      });
      if (!limitsRes.ok()) {
        errors.push(`restore limits failed: HTTP ${limitsRes.status()} ${await limitsRes.text()}`);
      }
    } catch (err) {
      errors.push(`restore limits threw: ${String(err)}`);
    }

    try {
      const pricingRes = await request.patch(`${apiUrl}/v1/settings/pricing`, {
        headers,
        data: {
          cost_tracking_enabled: pricing.cost_tracking_enabled,
          sources: pricing.sources.map((s) => ({ id: s.id, enabled: s.enabled })),
        },
      });
      if (!pricingRes.ok()) {
        errors.push(`restore pricing failed: HTTP ${pricingRes.status()} ${await pricingRes.text()}`);
      }
    } catch (err) {
      errors.push(`restore pricing threw: ${String(err)}`);
    }

    // Verify restored device settings by independent reread so silent cleanup failure fails the test.
    try {
      const [afterLimits, afterPricing] = await Promise.all([
        apiJson<SettingsLimitsResponse>(request, "GET", "/v1/settings/limits"),
        apiJson<SettingsPricingResponse>(request, "GET", "/v1/settings/pricing"),
      ]);
      if ((afterLimits.spend_ceiling_enabled ?? false) !== expectedLimits.spend_ceiling_enabled) {
        errors.push(
          `limits.spend_ceiling_enabled mismatch: got ${String(afterLimits.spend_ceiling_enabled)}, ` +
          `want ${String(expectedLimits.spend_ceiling_enabled)}`,
        );
      }
      if ((afterLimits.session_spend_ceiling_nano_usd ?? null) !== expectedLimits.session_spend_ceiling_nano_usd) {
        errors.push(
          `limits.session_spend_ceiling_nano_usd mismatch: got ${String(afterLimits.session_spend_ceiling_nano_usd)}, ` +
          `want ${String(expectedLimits.session_spend_ceiling_nano_usd)}`,
        );
      }
      if (afterPricing.cost_tracking_enabled !== pricing.cost_tracking_enabled) {
        errors.push(
          `pricing.cost_tracking_enabled mismatch: got ${String(afterPricing.cost_tracking_enabled)}, ` +
          `want ${String(pricing.cost_tracking_enabled)}`,
        );
      }
      const actualEnabledSources = afterPricing.sources
        .filter((s) => s.enabled)
        .map((s) => s.id)
        .sort();
      if (JSON.stringify(actualEnabledSources) !== JSON.stringify(expectedEnabledSources)) {
        errors.push(
          `pricing.sources mismatch: got ${JSON.stringify(actualEnabledSources)}, ` +
          `want ${JSON.stringify(expectedEnabledSources)}`,
        );
      }
    } catch (err) {
      errors.push(`restore verification reread threw: ${String(err)}`);
    }

    if (errors.length > 0) {
      throw new Error(`Device spend settings restore failed:\n- ${errors.join("\n- ")}`);
    }
  };
}

function costSummaryFixture(opts: {
  estimated_usd: number;
  priced: boolean;
}): CostSummary {
  const nano = Math.round(opts.estimated_usd * 1e9);
  return {
    scope: "session",
    estimated_nano_usd: nano,
    estimate_coverage: opts.priced ? "complete" : "unpriced",
    unpriced_tokens: opts.priced ? 0 : 15,
    pricing_provenance: [],
    token_totals: { prompt: opts.priced ? 1 : 10, completion: opts.priced ? 1 : 5 },
    coordinator: {
      estimated_nano_usd: nano,
      token_totals: { prompt: opts.priced ? 1 : 10, completion: opts.priced ? 1 : 5 },
    },
    workers: {
      estimated_nano_usd: 0,
      token_totals: { prompt: 0, completion: 0 },
      task_count: 0,
    },
    summarizer: {
      estimated_nano_usd: 0,
      token_totals: { prompt: 0, completion: 0 },
    },
  };
}

async function openBudgetsEditor(
  page: Page,
  scope: { projectId: string; sessionId: string },
) {
  await page.waitForFunction(
    ({ sessionId }) =>
      (window as unknown as HarnessWindow).__harness?.state().sessionId ===
      sessionId,
    scope,
    { timeout: 30_000 },
  );
  const published = await page.evaluate(
    ({ projectId, sessionId }) =>
      (window as unknown as HarnessWindow).__harness?.publishNotice(
        {
          code: "session_spend_ceiling_reached",
          title: "Spend ceiling reached",
          message: "Open budgets to review this session's spend ceiling.",
        },
        { kind: "session", projectId, sessionId },
      ),
    scope,
  );
  expect(published?.ok).toBe(true);
  await expect(page.getByTestId("spend-ceiling-reached-nudge")).toBeVisible({
    timeout: 15_000,
  });
  await page.getByTestId("system-nudge-secondary").click();
  await expect(page.getByTestId("budgets-editor")).toBeVisible({
    timeout: 30_000,
  });
}

webE2e.describe("spend safety ceiling den", () => {
  webE2e(
    "Budgets enable + unpriced readout says not enforced",
    async ({ page, request }) => {
      const restoreDeviceSettings = await captureDeviceSpendSettings(request!);
      try {
        await page.route("**/v1/cost/summary**", async (route) => {
          await route.fulfill({
            status: 200,
            contentType: "application/json",
            json: costSummaryFixture({ estimated_usd: 0, priced: false }),
          });
        });

        await enableCostTracking(request!);
        const project = await bootstrapChatSession(page, request);
        await updateSpendCeiling(request!, {
          session_spend_ceiling_usd: 5,
          spend_ceiling_enabled: true,
        });
        await updateSpendCeiling(request!, {
          session_spend_ceiling_usd: 5,
          spend_ceiling_enabled: true,
        }, project.id);
        await expect(liveChatStage(page).getByTestId("chat-composer")).toBeVisible({
          timeout: 90_000,
        });

        const sessionId = await settledChatSessionId(page);
        await openBudgetsEditor(page, { projectId: project.id, sessionId });
        await expect(page.getByTestId("spend-ceiling-enabled")).toBeChecked({
          timeout: 15_000,
        });
        const readout = page.getByTestId("spend-ceiling-readout");
        await expect(readout).toHaveAttribute("data-kind", "unpriced");
        await expect(readout).toContainText("not enforced (pricing unavailable)");
        await expect(readout).not.toContainText(/lycaon/i);
      } finally {
        await restoreDeviceSettings();
      }
    },
  );

  for (const failureStage of ["none", "limits", "refusal", "resume"] as const) {
    webE2e(
      `reached card raises the ceiling and continues after ${failureStage} failure`,
      async ({ page, request }) => {
        const restoreDeviceSettings = await captureDeviceSpendSettings(request!);
        try {
          // The chip reads the cost summary once at boot; later reads follow only a cost invalidation.
          await page.route("**/v1/cost/summary**", async (route) => {
            await route.fulfill({
              status: 200,
              contentType: "application/json",
              json: costSummaryFixture({ estimated_usd: 5.12, priced: true }),
            });
          });
          await enableCostTracking(request!);
          const project = await bootstrapChatSession(page, request);
          const sessionId = await settledChatSessionId(page);
          expect(sessionId).toBeTruthy();

          await updateSpendCeiling(request!, {
            session_spend_ceiling_usd: 5,
            spend_ceiling_enabled: true,
          });
          // The host keeps a project ceiling only when it is tighter than the device's.
          await updateSpendCeiling(request!, {
            session_spend_ceiling_usd: 4,
            spend_ceiling_enabled: true,
          }, project.id);
          const projectBefore = await apiJson<SettingsLimitsResponse>(
            request!, "GET", `/v1/settings/limits?project_id=${encodeURIComponent(project.id)}`,
          );
          expect(projectBefore.session_spend_ceiling_nano_usd).toBe(4 * 1_000_000_000);
          const costChip = page.getByTestId("status-chip-cost");
          // The ratio is capped at 1 once spend passes the ceiling.
          await expect(costChip).toHaveAttribute("data-ceiling-ratio", "1.00", { timeout: 30_000 });

          await page.waitForFunction(
            () =>
              (window as unknown as HarnessWindow).__harness != null,
            undefined,
            { timeout: 30_000 },
          );
          const published = await page.evaluate(
            ({ projectId, sessionId }) => {
              const h = (window as unknown as HarnessWindow).__harness;
              return h?.publishNotice(
                {
                  code: "session_spend_ceiling_reached",
                  title: "Spend ceiling reached",
                  message:
                    "This session stopped at its spend ceiling ($4.00). It has spent about $5.12.",
                },
                { kind: "session", projectId, sessionId },
              );
            },
            { projectId: project.id, sessionId },
          );
          expect(published?.ok).toBe(true);

          const nudge = page.getByTestId("spend-ceiling-reached-nudge");
          await expect(nudge).toBeVisible({ timeout: 15_000 });
          const primary = nudge.getByTestId("system-nudge-primary");
          const writes: Response[] = [];
          let attempts = 0;
          const continuations: string[] = [];
          page.on("response", response => {
            if (response.request().method() === "PATCH" && new URL(response.url()).pathname.endsWith("/v1/settings/limits")) {
              writes.push(response);
            }
          });
          await page.route("**/v1/settings/limits**", async (route) => {
            if (route.request().method() !== "PATCH") return route.continue();
            attempts++;
            if (attempts === 1) {
              if (failureStage === "limits") {
                await route.fulfill({ status: 500, json: { message: "Unavailable", code: "internal_error" } satisfies WireError });
                return;
              }
              if (failureStage === "refusal") {
                // Let the host reject an invalid ceiling before committing any write.
                await route.continue({
                  postData: JSON.stringify({ ...route.request().postDataJSON(), session_spend_ceiling_nano_usd: -1 }),
                });
                return;
              }
            }
            await route.continue();
          });
          await page.route(`**/v1/sessions/${sessionId}/prompts`, async (route) => {
            continuations.push(route.request().postDataJSON().text);
            if (failureStage === "resume" && continuations.length === 1) {
              await route.fulfill({ status: 500, json: { message: "Unavailable", code: "internal_error" } satisfies WireError });
              return;
            }
            await route.continue();
          });

          await primary.click();
          if (failureStage !== "none") {
            const alert = nudge.getByRole("alert");
            await expect(alert).toBeVisible();
            await expect(primary).toBeEnabled();
            if (failureStage === "resume") {
              expect(writes).toHaveLength(2);
              expect(continuations).toHaveLength(1);
            } else {
              expect(continuations).toHaveLength(0);
              expect(writes).toHaveLength(1);
              const [failure] = writes;
              if (!failure) throw new Error("Missing limits response");
              expect(new URL(failure.url()).searchParams.has("project_id")).toBe(false);
              expect(failure.status()).toBe(failureStage === "refusal" ? 400 : 500);
              expect((await failure.json()).code).toBe(failureStage === "refusal" ? "invalid_request" : "internal_error");
            }
            if (failureStage === "limits") {
              // A 500 leaves the outcome unknown. Reconcile before authorizing a fresh raise.
              const [read] = await Promise.all([
                page.waitForResponse(response =>
                  response.request().method() === "GET" && response.url().endsWith("/v1/settings/limits")),
                primary.click(),
              ]);
              expect(read.ok()).toBeTruthy();
              expect(await read.json()).toMatchObject({ scope: "global", session_spend_ceiling_nano_usd: 5_000_000_000 });
              await expect(alert).toBeVisible();
              await expect(primary).toBeEnabled();
              expect(attempts).toBe(1);
              expect(writes).toHaveLength(1);
              expect(continuations).toHaveLength(0);
            }
            await primary.click();
          }
          await expect(nudge).toHaveCount(0, { timeout: 15_000 });
          const failedWrite = failureStage === "limits" || failureStage === "refusal";
          expect(attempts).toBe(failedWrite ? 3 : 2);
          expect(writes).toHaveLength(attempts);
          expect(writes.slice(-2).map(response => [
            new URL(response.url()).searchParams.get("project_id"), response.status(),
          ])).toEqual([[null, 200], [project.id, 200]]);
          for (const [path, ceiling] of [
            ["/v1/settings/limits", 10_000_000_000],
            [`/v1/settings/limits?project_id=${encodeURIComponent(project.id)}`, 8_000_000_000],
          ] as const) {
            const limits = await apiJson<SettingsLimitsResponse>(request!, "GET", path);
            expect(limits).toMatchObject({ spend_ceiling_enabled: true, session_spend_ceiling_nano_usd: ceiling });
          }
          await expect(costChip).toHaveAttribute("data-ceiling-ratio", (5.12 / 8).toFixed(2));
          expect(continuations).toHaveLength(failureStage === "resume" ? 2 : 1);
          const [prompt] = continuations;
          if (!prompt?.trim()) throw new Error("Missing continuation prompt");
          if (failureStage === "resume") expect(continuations[1]).toBe(prompt);
          const sent = liveChatStage(page).getByTestId("transcript-article-user");
          await expect(sent).toHaveCount(1, { timeout: 30_000 });
          await expect(sent).toBeVisible();
          await expect(sent).toContainText(prompt);
        } finally {
          await restoreDeviceSettings();
        }
      },
    );

  }

  webE2e("Open budgets secondary navigates to Advanced Budgets", async ({
    page,
    request,
  }) => {
    const project = await bootstrapChatSession(page, request);
    const sessionId = await settledChatSessionId(page);
    await page.waitForFunction(
      () => (window as unknown as HarnessWindow).__harness != null,
      undefined,
      { timeout: 30_000 },
    );
    const published = await page.evaluate(
      ({ projectId, sessionId }) => {
        return (window as unknown as HarnessWindow).__harness?.publishNotice(
          {
            code: "session_spend_ceiling_reached",
            title: "Spend ceiling reached",
            message: "This session stopped at its spend ceiling ($5.00).",
          },
          { kind: "session", projectId, sessionId },
        );
      },
      { projectId: project.id, sessionId },
    );
    expect(published?.ok).toBe(true);
    await expect(page.getByTestId("spend-ceiling-reached-nudge")).toBeVisible({
      timeout: 15_000,
    });
    await page.getByTestId("system-nudge-secondary").click();
    await expect(page.getByTestId("settings-view")).toBeVisible({
      timeout: 30_000,
    });
    await expect(page.getByTestId("budgets-editor")).toBeVisible({
      timeout: 30_000,
    });
  });

  webE2e(
    "approaching warn chip, nudge, dismiss, and ceiling-off silence",
    async ({ page, request }) => {
      const restoreDeviceSettings = await captureDeviceSpendSettings(request!);
      try {
        await page.route("**/v1/cost/summary**", async (route) => {
          await route.fulfill({
            status: 200,
            contentType: "application/json",
            json: costSummaryFixture({ estimated_usd: 4.25, priced: true }),
          });
        });
        await enableCostTracking(request!);
        await updateSpendCeiling(request!, {
          session_spend_ceiling_usd: 5,
          spend_ceiling_enabled: true,
        });
        const project = await bootstrapChatSession(page, request);
        await updateSpendCeiling(request!, {
          session_spend_ceiling_usd: 5,
          spend_ceiling_enabled: true,
        }, project.id);
        await page.reload();
        await expect(liveChatStage(page).getByTestId("chat-composer")).toBeVisible({
          timeout: 90_000,
        });

        const costChip = page.getByTestId("status-chip-cost");
        await expect(costChip).toBeVisible({ timeout: 15_000 });
        await expect(costChip).toHaveClass(/den-status-chip--warn/);

        const approaching = liveChatStage(page).getByTestId(
          "spend-ceiling-approaching-nudge",
        );
        await expect(approaching).toBeVisible({ timeout: 15_000 });
        await expect(approaching).toContainText("Approaching the spend ceiling");
        await expect(approaching).not.toContainText(/lycaon/i);
        await approaching.getByRole("button", { name: "Dismiss", exact: true }).click();
        await expect(approaching).toHaveCount(0, { timeout: 15_000 });

        await updateSpendCeiling(request!, {
          session_spend_ceiling_usd: 5,
          spend_ceiling_enabled: false,
        });
        await page.reload();
        await expect(liveChatStage(page).getByTestId("chat-composer")).toBeVisible({
          timeout: 90_000,
        });
        const chipOff = page.getByTestId("status-chip-cost");
        await expect(chipOff).toBeVisible({ timeout: 15_000 });
        await expect(chipOff).not.toHaveClass(/den-status-chip--warn/);
        await expect(
          liveChatStage(page).getByTestId("spend-ceiling-approaching-nudge"),
        ).toHaveCount(0);
      } finally {
        await restoreDeviceSettings();
      }
    },
  );
});
