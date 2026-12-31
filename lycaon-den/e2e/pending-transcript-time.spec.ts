import { expect, type Page } from "@playwright/test";
import type { HarnessApi } from "../src/platform/harness/harness-driver.ts";
import {
  apiSeedSessionTranscript,
  bootstrapChatSession,
  holdPromptRequest,
  liveChatStage,
  openNewChatSession,
  openSessionRow,
  settledChatSessionId,
  transcriptMessages,
  waitForChatComposerReady,
  webE2e,
} from "./helpers.ts";

async function manualReplies(page: Page) {
  await page.evaluate(() => (window as unknown as { __harness: HarnessApi }).__harness.llm.manual());
}

async function finishReply(page: Page) {
  await page.evaluate(async () => {
    const llm = (window as unknown as { __harness: HarnessApi }).__harness.llm;
    await llm.pending(30_000);
    await llm.auto("Finished.");
    await llm.respond({ text: "Finished." });
  });
}

async function tailDistance(page: Page) {
  return liveChatStage(page).locator(".den-chat-stream").evaluate((host) => {
    const body = host.querySelector<HTMLElement>(".den-chat-stream-body");
    const end = host.querySelector<HTMLElement>("[data-transcript-end]");
    if (!body || !end) throw new Error("Missing transcript tail");
    return host.getBoundingClientRect().bottom - end.getBoundingClientRect().bottom -
      (Number.parseFloat(getComputedStyle(body).paddingBottom) || 0);
  });
}

async function readerPosition(page: Page) {
  return liveChatStage(page).locator(".den-chat-stream").evaluate((host) => {
    const top = host.getBoundingClientRect().top;
    const row = [...host.querySelectorAll<HTMLElement>("[data-msg-id]")]
      .find((node) => node.getBoundingClientRect().bottom > top);
    return row ? { key: row.dataset.msgId, offset: top - row.getBoundingClientRect().top } : null;
  });
}

webE2e.describe("pending transcript time", () => {
  // Choose a midday-safe timezone with >=4h margin on both sides of local midnight so -61m never crosses midnight.
  webE2e.use({ timezoneId: new Date().getUTCHours() < 5 || new Date().getUTCHours() >= 21 ? "Etc/GMT+12" : "UTC" });
  webE2e.afterEach(async ({ page }) => {
    await page.evaluate(async () => {
      const harness = (window as unknown as { __harness?: HarnessApi }).__harness;
      if (harness?.llm) await harness.llm.auto("Finished.");
    });
  });
  for (const scenario of ["new chat", "finished turn", "multiline draft", "scrolled chat"] as const) {
    webE2e(`submitted bubble stays fixed through confirmation from a ${scenario}`, async ({ page, request }, testInfo) => {
      await bootstrapChatSession(page, request);
      const stage = liveChatStage(page);
      const composer = await waitForChatComposerReady(page);
      await manualReplies(page);
      if (scenario !== "new chat") {
        await composer.fill("Earlier turn.");
        await composer.press("Enter");
        await page.evaluate(async () => {
          const llm = (window as unknown as { __harness: HarnessApi }).__harness.llm;
          await llm.pending(30_000);
          const text = "Earlier answer.\n\n" + "History that fills the chat viewport. ".repeat(300);
          await llm.auto(text);
          await llm.respond({ text });
          await (window as unknown as { __harness: HarnessApi }).__harness.waitForIdle();
        });
        await expect(stage.getByTestId("turn-tail").first()).not.toHaveAttribute("aria-hidden", "true");
        await expect(stage.getByTestId("thinking-indicator")).toHaveCount(0);
        await manualReplies(page);
      }
      if (scenario === "scrolled chat") {
        const stream = stage.locator(".den-chat-stream");
        await stream.focus();
        await page.keyboard.press("Home");
        await expect.poll(() => stream.evaluate(element => element.scrollTop)).toBe(0);
      }
      const marker = "Keep this message in place.";
      const prompt = scenario === "multiline draft" ? Array(8).fill(marker).join("\n") : marker;
      const held = await holdPromptRequest(page, prompt);
      await composer.fill(prompt);
      const sampling = stage.evaluate(async (root, text) => {
        const samples: {
          count: number;
          top: number;
          height: number;
          pending: boolean;
          composerHeight: number;
          offset: number;
        }[] = [];
        let seenFirst = false;
        let confirmedFrames = 0;
        while (confirmedFrames < 30) {
          // Resize observers settle geometry after animation callbacks, before paint.
          await new Promise<void>(resolve => requestAnimationFrame(() => setTimeout(resolve, 0)));
          const matches = [...root.querySelectorAll<HTMLElement>(".bubble--user")]
            .filter(element => element.textContent?.includes(text));
          if (!seenFirst && matches.length === 0) continue;
          seenFirst = true;
          const bubble = matches[0];
          const rect = bubble?.getBoundingClientRect();
          const pending = bubble ? bubble.dataset.testid === "pending-send-bubble" : false;
          samples.push({
            count: matches.length,
            top: rect?.top ?? -1,
            height: rect?.height ?? -1,
            pending,
            composerHeight: root.querySelector(".den-composer")?.getBoundingClientRect().height ?? 0,
            offset: root.querySelector(".den-chat-stream")?.scrollTop ?? 0,
          });
          if (matches.length === 1 && !pending) confirmedFrames += 1;
        }
        return samples;
      }, marker);
      try {
        await composer.press("Enter");
        await held.intercepted;
        await expect(stage.getByTestId("pending-send-bubble")).toBeVisible();
        await page.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
      } finally {
        held.release();
      }
      await expect(stage.getByTestId("transcript-article-user").filter({ hasText: prompt })).toBeVisible();
      const samples = await sampling;
      await testInfo.attach("submission-layout", { body: JSON.stringify(samples, null, 2), contentType: "application/json" });
      expect(samples.length).toBeGreaterThan(0);
      // Every frame from first paint must show exactly one bubble (no gap frames, no duplicates).
      expect(samples.filter(sample => sample.count !== 1)).toEqual([]);
      // Strict monotonic pending -> bound handoff with no regression back to pending.
      const firstBound = samples.findIndex(sample => !sample.pending);
      expect(firstBound).toBeGreaterThan(0);
      expect(samples.slice(0, firstBound).every(sample => sample.pending)).toBe(true);
      expect(samples.slice(firstBound).every(sample => !sample.pending)).toBe(true);
      expect(Math.max(...samples.map(sample => sample.top)) - Math.min(...samples.map(sample => sample.top))).toBeLessThan(2);
      expect(Math.max(...samples.map(sample => sample.height)) - Math.min(...samples.map(sample => sample.height))).toBeLessThan(2);
      await finishReply(page);
      await expect(stage.getByTestId("transcript-article-assistant").last()).toContainText("Finished.");
    });
  }
  for (const scenario of ["first send", "new day", "quiet hour"] as const) {
    webE2e(`${scenario} has its final date spacing before confirmation`, async ({ page, request }, testInfo) => {
      await bootstrapChatSession(page, request);
      const sessionId = await settledChatSessionId(page);
      await manualReplies(page);
      const markerTestId = scenario === "quiet hour" ? "transcript-gap-time" : "transcript-day";
      if (scenario !== "first send") {
        const age = scenario === "new day" ? 48 * 60 * 60_000 : 61 * 60_000;
        const previous = new Date(Date.now() - age);
        await apiSeedSessionTranscript(request, sessionId, transcriptMessages([{
          id: crypto.randomUUID(), role: "assistant", content: "Earlier conversation.",
          created_at: previous.toISOString(), seq: 1, ord: 1,
        }]));
        await expect(liveChatStage(page).getByText("Earlier conversation.", { exact: true })).toBeVisible();
      }
      const stage = liveChatStage(page);
      const composer = await waitForChatComposerReady(page);
      const prompt = `Check ${scenario}.`;
      const held = await holdPromptRequest(page, prompt);
      await composer.fill(prompt);
      await composer.press("Enter");
      await held.intercepted;
      const pending = stage.getByTestId("pending-send-bubble");
      let operationId: string | null = null;
      let before: { top: number; height: number; gap: number } | null = null;
      try {
        await expect(pending).toBeVisible();
        operationId = await pending.getAttribute("data-operation-id");
        await expect(stage.getByTestId(markerTestId).last()).toBeVisible();
        before = await pending.evaluate((bubble) => {
          const row = bubble.closest<HTMLElement>(".transcript-viewport-row");
          const previous = row?.previousElementSibling;
          if (!row || !previous) throw new Error("Pending row has no time marker");
          const bounds = bubble.getBoundingClientRect();
          return { top: bounds.top, height: bounds.height, gap: bounds.top - previous.getBoundingClientRect().bottom };
        });
        await page.screenshot({ path: testInfo.outputPath(`${scenario.replaceAll(" ", "-")}-pending.png`) });
      } finally {
        held.release();
      }
      if (!operationId || !before) throw new Error("Pending row was not measured");
      const confirmed = stage.locator(`[data-msg-id="${operationId}"]`).getByTestId("transcript-article-user");
      await expect(confirmed).toBeVisible();
      await expect(pending).toHaveCount(0);
      const after = await confirmed.evaluate((bubble) => {
        const previous = bubble.closest(".transcript-viewport-row")?.previousElementSibling;
        if (!previous) throw new Error("Confirmed row has no time marker");
        const bounds = bubble.getBoundingClientRect();
        return {
          top: bounds.top,
          height: bounds.height,
          gap: bounds.top - previous.getBoundingClientRect().bottom,
          marker: previous.getAttribute("data-testid") ?? previous.querySelector("[data-testid]")?.getAttribute("data-testid") ?? null,
        };
      });
      expect(after.marker).toBe(markerTestId);
      expect(Math.abs(after.height - before.height)).toBeLessThanOrEqual(1);
      expect(Math.abs(after.top - before.top)).toBeLessThanOrEqual(1);
      expect(Math.abs(after.gap - before.gap)).toBeLessThanOrEqual(1);
      await finishReply(page);
      await expect(stage.getByTestId("transcript-article-assistant").last()).toContainText("Finished.");
      await expect(page.getByTestId("stream-scroll-jump")).toHaveAttribute("aria-hidden", "true");
    });
  }

  webE2e("quiet hour stays deterministic against a fixed midday vs midnight clock", async ({ page, request }) => {
    for (const clockCase of [
      { label: "midday same day", nowIso: "2026-06-15T14:30:00.000Z", expectedMarker: "transcript-gap-time" },
      { label: "across midnight", nowIso: "2026-06-15T00:30:00.000Z", expectedMarker: "transcript-day" },
    ] as const) {
      await page.clock.setFixedTime(new Date(clockCase.nowIso));
      await bootstrapChatSession(page, request);
      const sessionId = await settledChatSessionId(page);
      await manualReplies(page);
      const previous = new Date(Date.parse(clockCase.nowIso) - 61 * 60_000);
      await apiSeedSessionTranscript(request, sessionId, transcriptMessages([{
        id: crypto.randomUUID(), role: "assistant", content: `Prior ${clockCase.label}.`,
        created_at: previous.toISOString(), seq: 1, ord: 1,
      }]));
      const stage = liveChatStage(page);
      await expect(stage.getByText(`Prior ${clockCase.label}.`, { exact: true })).toBeVisible();
      const composer = await waitForChatComposerReady(page);
      const prompt = `Clock check ${clockCase.label}.`;
      const held = await holdPromptRequest(page, prompt);
      await composer.fill(prompt);
      await composer.press("Enter");
      await held.intercepted;
      try {
        const pending = stage.getByTestId("pending-send-bubble");
        await expect(pending).toBeVisible();
        const marker = await pending.evaluate((bubble) => {
          const previousRow = bubble.closest<HTMLElement>(".transcript-viewport-row")?.previousElementSibling;
          return previousRow?.getAttribute("data-testid") ?? previousRow?.querySelector("[data-testid]")?.getAttribute("data-testid") ?? null;
        });
        expect(marker, clockCase.label).toBe(clockCase.expectedMarker);
      } finally {
        held.release();
      }
      await finishReply(page);
    }
  });

  webE2e("a failed first send removes its date and a retry follows with reduced motion", async ({ page, request }) => {
    await bootstrapChatSession(page, request);
    await page.emulateMedia({ reducedMotion: "reduce" });
    await manualReplies(page);
    const stage = liveChatStage(page);
    const composer = await waitForChatComposerReady(page);
    const prompt = "Retry this message.";
    let fail = true;
    await page.route("**/v1/sessions/*/prompts", async (route) => {
      if (fail) {
        fail = false;
        await route.abort("failed");
      } else {
        await route.continue();
      }
    });
    await composer.fill(prompt);
    await composer.press("Enter");
    await expect(composer).toHaveValue(prompt);
    await expect(stage.getByTestId("pending-send-bubble")).toHaveCount(0);
    await expect(stage.getByTestId("transcript-day")).toHaveCount(0);
    const held = await holdPromptRequest(page, prompt);
    await composer.press("Enter");
    await held.intercepted;
    try {
      await expect(stage.getByTestId("pending-send-bubble")).toBeVisible();
      await expect(stage.getByTestId("transcript-day")).toHaveCount(1);
    } finally {
      held.release();
    }
    await expect(stage.getByTestId("transcript-article-user").filter({ hasText: prompt })).toHaveCount(1);
    await expect(stage.getByTestId("transcript-day")).toHaveCount(1);
    await finishReply(page);
    await expect(page.getByTestId("stream-scroll-jump")).toHaveAttribute("aria-hidden", "true");
  });

  webE2e("scrolling away during a delayed send survives confirmation and subsequent output", async ({ page, request }) => {
    await bootstrapChatSession(page, request);
    const sessionId = await settledChatSessionId(page);
    await apiSeedSessionTranscript(request, sessionId, transcriptMessages(
      Array.from({ length: 100 }, (_, i) => ({
        id: crypto.randomUUID(), role: i % 2 ? "assistant" as const : "user" as const,
        content: `History ${i}: ${"Keep this reading position. ".repeat(15)}`,
        created_at: new Date(Date.now() - 60_000 + i).toISOString(), ord: i + 1, seq: i + 1,
      })),
    ));
    await manualReplies(page);
    const stage = liveChatStage(page);
    const composer = await waitForChatComposerReady(page);
    const held = await holdPromptRequest(page, "Delayed send.");
    await composer.fill("Delayed send.");
    await composer.press("Enter");
    await held.intercepted;
    let before: Awaited<ReturnType<typeof readerPosition>> = null;
    try {
      await expect(stage.getByTestId("pending-send-bubble")).toBeVisible();
      await expect.poll(async () => Math.abs(await tailDistance(page)) <= 2).toBe(true);
      const box = await stage.locator(".den-chat-stream").boundingBox();
      if (!box) throw new Error("Missing scrollport");
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
      for (let step = 0; step < 8; step += 1) await page.mouse.wheel(0, -400);
      await expect(page.getByTestId("stream-scroll-jump")).toHaveAttribute("aria-hidden", "false");
      await expect.poll(() => stage.locator(".den-chat-stream").evaluate(async (host) => {
        const url = "/src/platform/scrolling/scrollport-motion.ts";
        const { scrollportMotionForViewport } = await import(/* @vite-ignore */ url);
        return scrollportMotionForViewport(host)?.input.isDirectInputActive();
      })).toBe(false);
      before = await readerPosition(page);
    } finally {
      held.release();
    }
    if (!before) throw new Error("No history row at the reading position");
    await finishReply(page);
    const expected = before;
    await expect.poll(async () => {
      const after = await readerPosition(page);
      return after !== null && after.key === expected.key && Math.abs(after.offset - expected.offset) <= 2;
    }).toBe(true);
    await expect(page.getByTestId("stream-scroll-jump")).toHaveAttribute("aria-hidden", "false");
    await page.getByTestId("stream-scroll-jump").click();
    await expect.poll(async () => Math.abs(await tailDistance(page)) <= 2).toBe(true);
    await expect(stage.getByTestId("transcript-article-user").filter({ hasText: "Delayed send." })).toBeVisible();
  });

  webE2e("reopening preserves the first day label above its message", async ({ page, request }) => {
    await bootstrapChatSession(page, request);
    const sessionId = await settledChatSessionId(page);
    await apiSeedSessionTranscript(request, sessionId, transcriptMessages(
      Array.from({ length: 40 }, (_, i) => ({
        id: crypto.randomUUID(), role: i % 2 ? "assistant" as const : "user" as const,
        content: `Reading ${i}: ${"Keep this reading position. ".repeat(15)}`,
        created_at: new Date(Date.now() - 60_000 + i).toISOString(), ord: i + 1, seq: i + 1,
      })),
    ));
    const stage = liveChatStage(page);
    await expect(stage.locator("[data-msg-id]").first()).toBeVisible();
    // The reader starts once the seeded history has arrived. While rows still stream in, the
    // tail pin writes the offset, and a wheel the browser applies before dispatching it to the
    // page merges with that write instead of reaching the top.
    await expect(stage.locator(".transcript-viewport-row").getByText("Reading 39:", { exact: false })).toBeAttached();
    await expect.poll(() => stage.locator(".den-chat-stream").evaluate(async (host) => {
      const extent = host.scrollHeight;
      for (let frame = 0; frame < 5; frame++) await new Promise(requestAnimationFrame);
      return host.scrollHeight === extent;
    })).toBe(true);
    const box = await stage.locator(".den-chat-stream").boundingBox();
    if (!box) throw new Error("Missing scrollport");
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await page.mouse.wheel(0, -100_000);
    await expect.poll(() => stage.locator(".den-chat-stream").evaluate((host) => host.scrollTop)).toBe(0);
    await expect(stage.getByTestId("transcript-day")).toBeVisible();
    await expect.poll(() => stage.locator(".den-chat-stream").evaluate(async (host) => {
      const url = "/src/platform/scrolling/scrollport-motion.ts";
      const { scrollportMotionForViewport } = await import(/* @vite-ignore */ url);
      return scrollportMotionForViewport(host)?.input.isDirectInputActive();
    })).toBe(false);
    const before = await readerPosition(page);
    await openNewChatSession(page);
    await openSessionRow(page, sessionId);
    await expect.poll(async () => {
      const after = await readerPosition(page);
      return after !== null && before !== null && after.key === before.key && Math.abs(after.offset - before.offset) <= 2
        ? "same row"
        : JSON.stringify({ before, after });
    }).toBe("same row");
    // Verify post-reopen stabilization across consecutive frames, scrollTop===0, and day label visibility.
    await expect(stage.getByTestId("transcript-day").first()).toBeVisible();
    const stabilized = await stage.locator(".den-chat-stream").evaluate(async (host) => {
      for (let frame = 0; frame < 10; frame += 1) {
        await new Promise((resolve) => requestAnimationFrame(resolve));
        if (host.scrollTop !== 0) return { ok: false, scrollTop: host.scrollTop };
      }
      const day = host.querySelector<HTMLElement>('[data-testid="transcript-day"]');
      const firstMsg = host.querySelector<HTMLElement>("[data-msg-id]");
      if (!day || !firstMsg) return { ok: false, scrollTop: host.scrollTop };
      return {
        ok: day.getBoundingClientRect().bottom <= firstMsg.getBoundingClientRect().top + 1,
        scrollTop: host.scrollTop,
      };
    });
    expect(stabilized).toEqual({ ok: true, scrollTop: 0 });
  });
});
