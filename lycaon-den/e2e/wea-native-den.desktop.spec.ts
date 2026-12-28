import { expect } from "@playwright/test";
import type { Message, Session } from "../src/api/types.ts";
import {
  apiJson,
  apiPostPrompt,
  bootstrapChatSession,
  liveChatStage,
  settledChatSessionId,
  waitForSessionReady,
  webE2e,
} from "./helpers.ts";

type PendingTurn = { pending: boolean; id: string; session_id: string };

type FocusSnapshot = {
  tagName: string;
  testId: string;
  role: string;
  ariaLabel: string;
  key: string;
};

async function readFocusSnapshot(page: import("@playwright/test").Page): Promise<FocusSnapshot> {
  return page.evaluate(() => {
    const el = document.activeElement as HTMLElement | null;
    const tagName = el?.tagName ?? "";
    const testId = el?.getAttribute("data-testid") ?? "";
    const role = el?.getAttribute("role") ?? "";
    const ariaLabel = el?.getAttribute("aria-label") ?? "";
    return {
      tagName,
      testId,
      role,
      ariaLabel,
      key: `${tagName}|${testId}|${role}|${ariaLabel}`,
    };
  });
}

/**
 * Desktop-stack Playwright browser keyboard-navigation verification.
 *
 * Runs against the desktop stack (`PLAYWRIGHT_E2E=desktop`) in a Playwright browser
 * session — NOT a native Tauri / WebKitGTK / WKWebView window. True native webview
 * evidence belongs to the native drivers (`native_den_linux.py`, `native_den_macos.py`,
 * and `webkit-harness/src/wea_native_probe.rs`). Records actual platform, browser engine,
 * and `isTauriRuntime` under a browser-tier schema so browser runs never satisfy a
 * native desktop evidence slot.
 */
webE2e("desktop-stack browser keyboard focus transition, API readback, and screenshot capture", async ({ page, request }, testInfo) => {
  expect(
    process.env.PLAYWRIGHT_E2E,
    "desktop-stack browser spec must run under PLAYWRIGHT_E2E=desktop",
  ).toBe("desktop");

  webE2e.setTimeout(120_000);

  await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  const manualHarness = process.env.LYCAON_LLM_MANUAL === "1";
  if (manualHarness) {
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
  }

  try {
    const prompt = await apiPostPrompt(request, sessionId, {
      text: "Desktop-stack browser keyboard navigation verification.",
    });
    expect(prompt.ok(), await prompt.text()).toBe(true);

    if (manualHarness) {
      const pending = await apiJson<PendingTurn>(
        request,
        "GET",
        `/harness/llm/pending?wait=30000&session_id=${sessionId}`,
      );
      expect(pending.pending).toBe(true);

      await apiJson(request, "POST", "/harness/llm/respond", {
        id: pending.id,
        content: "Desktop-stack browser navigation ready.",
      });
    }
    await waitForSessionReady(request, sessionId);
    const stage = liveChatStage(page);
    const assistantBubble = stage.getByTestId("transcript-article-assistant").last();
    if (manualHarness) {
      await expect(assistantBubble).toContainText(
        "Desktop-stack browser navigation ready.",
      );
    } else {
      await expect(assistantBubble).toBeVisible({ timeout: 30_000 });
      await expect(assistantBubble).not.toBeEmpty();
    }

    // Anchor focus on a known starting landmark (composer textarea/input in the active chat stage).
    const composer = stage.locator("textarea, [contenteditable='true'], input[type='text']").first();
    await expect(composer).toBeVisible({ timeout: 15_000 });
    await composer.focus();

    const beforeFocus = await readFocusSnapshot(page);
    expect(["TEXTAREA", "INPUT", "DIV"]).toContain(beforeFocus.tagName);
    expect(await composer.evaluate((el) => document.activeElement === el)).toBe(true);

    // Drive a real keyboard focus transition via Tab and verify focus actually moved off the composer.
    await page.keyboard.press("Tab");
    const afterTabFocus = await readFocusSnapshot(page);
    expect(afterTabFocus.tagName).not.toBe("");
    expect(afterTabFocus.tagName).not.toBe("BODY");
    expect(await composer.evaluate((el) => document.activeElement === el)).toBe(false);

    // Reverse transition via Shift+Tab should return focus to the exact starting composer element.
    await page.keyboard.press("Shift+Tab");
    const afterShiftTabFocus = await readFocusSnapshot(page);
    const returnedToComposer = await composer.evaluate((el) => document.activeElement === el);
    expect(returnedToComposer).toBe(true);

    // Independent API readback of session & transcript state.
    const session = await apiJson<Session>(request, "GET", `/v1/sessions/${sessionId}`);
    const transcript = await apiJson<{ messages: Message[] }>(
      request,
      "GET",
      `/v1/sessions/${sessionId}/messages`,
    );
    expect(session.id).toBe(sessionId);
    expect(session.status).toBe("idle");
    expect(
      transcript.messages.some(
        (m) =>
          m.role === "assistant" &&
          (manualHarness
            ? (m.content ?? "").includes("Desktop-stack browser navigation ready.")
            : (m.content ?? "").trim().length > 0),
      ),
    ).toBe(true);

    const platform = process.platform;
    const browserName = testInfo.project.use.browserName ?? "chromium";
    const isTauriRuntime = await page.evaluate(
      () => Boolean((window as unknown as { __TAURI_INTERNALS__?: unknown }).__TAURI_INTERNALS__),
    );

    // Capture browser-tier desktop-stack screenshot evidence with unambiguous filename/schema.
    const attachmentName = `wea-desktop-browser-den-${platform}-${browserName}`;
    const screenshotPath = testInfo.outputPath(`${attachmentName}.png`);
    await page.screenshot({ path: screenshotPath, fullPage: false });
    await testInfo.attach(attachmentName, {
      path: screenshotPath,
      contentType: "image/png",
    });

    const evidence = {
      schema: "wea-desktop-browser-den-v1",
      tier: "desktop-browser",
      desktopStackEnv: process.env.PLAYWRIGHT_E2E,
      platform,
      browserName,
      isTauriRuntime,
      sessionId,
      keyboardTransition: {
        before: beforeFocus,
        afterTab: afterTabFocus,
        afterShiftTab: afterShiftTabFocus,
        returnedToOrigin: returnedToComposer,
      },
      apiReadback: {
        sessionId: session.id,
        sessionStatus: session.status,
        messageCount: transcript.messages.length,
      },
      screenshotPath,
    };
    expect(evidence.schema).toBe("wea-desktop-browser-den-v1");
    expect(evidence.isTauriRuntime).toBe(false);
    console.log("WEA_DESKTOP_BROWSER_DEN_EVIDENCE:" + JSON.stringify(evidence));
  } finally {
    if (manualHarness) {
      await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Done." }).catch(() => undefined);
      const pending = await apiJson<PendingTurn>(request, "GET", "/harness/llm/pending").catch(() => undefined);
      if (pending?.pending) {
        await apiJson(request, "POST", "/harness/llm/respond", { id: pending.id, content: "Done." }).catch(() => undefined);
      }
    }
  }
});
