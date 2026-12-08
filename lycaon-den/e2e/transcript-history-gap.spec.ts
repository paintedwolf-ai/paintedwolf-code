import { expect, test, type Page, type Route } from "@playwright/test";
import {
  apiSeedSessionTranscript,
  apiUploadAttachment,
  bootstrapChatSession,
  liveChatStage,
  modelIndependentWebE2e,
  settledChatSessionId,
  transcriptMessages,
} from "./helpers.ts";
import {
  assertWheelObservationSettled,
  observeWheelSettlement,
} from "./fixtures/transcript-scroll-invariants.ts";


const SCROLLER = ".den-chat-stream";
const ROWS = 900;

async function visibleTranscriptSteps(page: Page): Promise<number[]> {
  return scroller(page).evaluate((host) => {
    const view = host.getBoundingClientRect();
    return [...host.querySelectorAll<HTMLElement>(".transcript-viewport-row[data-msg-id]")]
      .map((row) => ({ box: row.getBoundingClientRect(), text: row.textContent ?? "" }))
      .filter(({ box }) => box.bottom > view.top && box.top < view.bottom)
      .sort((a, b) => a.box.top - b.box.top)
      .map(({ text }) => Number(text.match(/Step (\d+)\./)?.[1] ?? Number.NaN))
      .filter(Number.isFinite);
  });
}

function expectContiguousSteps(steps: readonly number[]) {
  expect(steps.length, "the transcript viewport contains readable rows").toBeGreaterThan(0);
  for (let i = 1; i < steps.length; i++) {
    expect(steps[i], `visible rows ${steps.join(",")}`).toBe((steps[i - 1] ?? 0) + 1);
  }
}

async function wheelTranscript(page: Page, deltaY: number) {
  await test.step(`Wheel transcript by ${deltaY}px`, async () => {
    const host = scroller(page);
    const box = await host.boundingBox();
    if (!box) throw new Error("chat scroller is missing");
    const observation = await host.evaluateHandle(observeWheelSettlement);
    try {
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
      await page.mouse.wheel(0, deltaY);
      const outcome = await observation.evaluate(async (state) => {
        state.startFallback();
        return state.settled;
      });
      assertWheelObservationSettled(deltaY, outcome);
    } finally {
      await observation.evaluate((state) => state.cleanup());
      await observation.dispose();
    }
  });
}

async function readTranscriptBackTo(page: Page, step: number) {
  for (;;) {
    await wheelTranscript(page, -3_000);
    // Backward seeks can enter unloaded history before its page arrives.
    let steps: number[] = [];
    await expect.poll(async () => {
      steps = await visibleTranscriptSteps(page);
      return steps.length;
    }, { timeout: 10_000, intervals: [16, 32, 64] }).toBeGreaterThan(0);
    expectContiguousSteps(steps);
    if (Math.min(...steps) <= step) return;
  }
}

async function readTranscriptForward(page: Page, until: (steps: readonly number[]) => boolean | Promise<boolean>) {
  let previous = await visibleTranscriptSteps(page);
  expectContiguousSteps(previous);
  for (;;) {
    await wheelTranscript(page, 500);
    const steps = await visibleTranscriptSteps(page);
    expectContiguousSteps(steps);
    // Every newly presented screen must overlap the reader's previous position.
    expect(Math.min(...steps), "reading forward cannot skip unseen rows").toBeLessThanOrEqual(Math.max(...previous) + 1);
    previous = steps;
    if (await until(steps)) return;
  }
}


function steps(count: number) {
  return Array.from({ length: count }, (_, index) => ({
    id: crypto.randomUUID(),
    role: index % 2 === 0 ? ("user" as const) : ("assistant" as const),
    content: `Step ${index + 1}.`,
    created_at: new Date(Date.UTC(2026, 8, 1, 12, 0, index)).toISOString(),
    seq: index + 1,
    ord: index + 1,
  }));
}

function conversation(count: number) {
  return transcriptMessages(steps(count));
}

const PDF_EXTRACTION = "hidden PDF extraction ".repeat(750);

/** Every tenth row, and the tail, is a user row whose PDF extraction the bubble hides behind a chip. */
function attachmentConversation(count: number, blobId: string) {
  return transcriptMessages(steps(count).map((step, index) => {
    if (index % 10 !== 0 && index !== count - 1) return step;
    const prose = `Step ${index + 1}. Review this document.`;
    return {
      ...step,
      role: "user" as const,
      content: prose + PDF_EXTRACTION,
      content_parts: [
        { content: prose, origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const },
        {
          content: PDF_EXTRACTION, origin: "attachment" as const, authority: "none" as const, trust_tier: "untrusted" as const,
          source: "report.pdf", media_type: "application/pdf", blob_id: blobId, size_bytes: PDF_EXTRACTION.length,
        },
      ],
    };
  }));
}

/** A minimal one-page PDF, so seeded attachment references resolve through real blob admission. */
function onePagePdf(): Buffer {
  const objects = [
    "<< /Type /Catalog /Pages 2 0 R >>",
    "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
    "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>",
    "<< /Length 0 >>\nstream\n\nendstream",
  ];
  let pdf = "%PDF-1.4\n";
  const offsets = objects.map((object, i) => {
    const offset = Buffer.byteLength(pdf);
    pdf += `${i + 1} 0 obj\n${object}\nendobj\n`;
    return offset;
  });
  const xref = Buffer.byteLength(pdf);
  pdf += `xref\n0 5\n0000000000 65535 f \n${offsets.map((offset) => `${String(offset).padStart(10, "0")} 00000 n \n`).join("")}`;
  pdf += `trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n${xref}\n%%EOF\n`;
  return Buffer.from(pdf);
}

const scroller = (page: Page) => liveChatStage(page).locator(SCROLLER);

/** The first row under the scrollport top and where it sits. */
async function readingRow(page: Page): Promise<{ key: string; top: number }> {
  return scroller(page).evaluate((host) => {
    const line = host.getBoundingClientRect().top;
    for (const row of host.querySelectorAll<HTMLElement>(".transcript-viewport-row[data-msg-id]")) {
      const box = row.getBoundingClientRect();
      if (box.bottom > line) return { key: row.dataset.msgId ?? "", top: box.top - line };
    }
    throw new Error("No transcript row crosses the scrollport top.");
  });
}

async function rowTop(page: Page, key: string): Promise<number | undefined> {
  return scroller(page).evaluate((host, msgId) => {
    const row = host.querySelector<HTMLElement>(`.transcript-viewport-row[data-msg-id="${CSS.escape(msgId)}"]`);
    return row ? row.getBoundingClientRect().top - host.getBoundingClientRect().top : undefined;
  }, key);
}

modelIndependentWebE2e("reading down from deep history reaches the live tail without skipping rows", async ({ page }) => {
  modelIndependentWebE2e.setTimeout(600_000);
  await bootstrapChatSession(page);
  const sessionId = await settledChatSessionId(page);
  // The harness seeds at most a thousand rows per request.
  const rows = conversation(ROWS);
  await apiSeedSessionTranscript(page.request, sessionId, rows.slice(0, 450));
  await apiSeedSessionTranscript(page.request, sessionId, rows.slice(450));
  await expect(liveChatStage(page).getByText(`Step ${ROWS}.`, { exact: true })).toBeVisible({ timeout: 30_000 });

  // Six hundred rows fit resident at once; reading back seven hundred fifty cuts history off from the tail.
  await readTranscriptBackTo(page, 150);
  expectContiguousSteps(await visibleTranscriptSteps(page));

  // Hold the page that leads back toward the tail to inspect the end of presented history.
  const newerPage = (url: URL) =>
    url.pathname.endsWith(`/v1/sessions/${sessionId}/messages`) && url.searchParams.has("after_message_id");
  let held = false;
  let releaseHeld = () => {};
  await page.route(newerPage, async (route: Route) => {
    if (held) return route.continue();
    held = true;
    await new Promise<void>((release) => { releaseHeld = release; });
    await route.continue();
  });
  await readTranscriptForward(page, () => held);
  // The end of history before the gap is not the latest message.
  await expect(page.getByTestId("stream-scroll-jump")).toHaveAttribute("aria-hidden", "false");
  const before = await readingRow(page);
  const response = page.waitForResponse((res) => res.url().includes(`/v1/sessions/${sessionId}/messages`) && res.url().includes("after_message_id="));
  releaseHeld();
  await response;
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  const after = await rowTop(page, before.key);
  expect(after, "the reading row stays mounted").toBeDefined();
  expect(Math.abs((after ?? 0) - before.top)).toBeLessThanOrEqual(2);
  await page.unroute(newerPage);

  await readTranscriptForward(page, (steps) => steps.includes(ROWS));
  expectContiguousSteps(await visibleTranscriptSteps(page));

  // Jumping to latest from deep history drops the cut-off pages and lands on the tail.
  await readTranscriptBackTo(page, 150);
  await page.getByTestId("stream-scroll-jump").click();
  await expect(liveChatStage(page).getByText(`Step ${ROWS}.`, { exact: true })).toBeVisible({ timeout: 30_000 });
  await expect(page.getByTestId("stream-scroll-jump")).toHaveAttribute("aria-hidden", "true");
  const tail = await visibleTranscriptSteps(page);
  expectContiguousSteps(tail);
  expect(Math.max(...tail)).toBe(ROWS);
});

modelIndependentWebE2e("PDF chips predict visible geometry and preserve cold-cache history traversal", async ({ page, request }) => {
  modelIndependentWebE2e.setTimeout(600_000);
  const project = await bootstrapChatSession(page, request, { debug: { verboseMode: false } });
  const upload = await apiUploadAttachment(request, project.id, "report.pdf", "application/pdf", onePagePdf());
  const rows = attachmentConversation(ROWS, upload.blob_id);
  const sessionId = await settledChatSessionId(page);
  for (let offset = 0; offset < rows.length; offset += 60) {
    await apiSeedSessionTranscript(request, sessionId, rows.slice(offset, offset + 60));
  }
  const tail = rows.at(-1)!;
  const row = scroller(page).locator(`.transcript-viewport-row[data-msg-id="${tail.id}"]`);
  await expect(row).toBeAttached({ timeout: 30_000 });
  await expect(row.getByTestId("transcript-attachment-chip")).toHaveText(/report.pdf/);
  await expect(row).not.toContainText("hidden PDF extraction");

  for (const width of [632, 898, 1129]) {
    const inner = liveChatStage(page).locator(".den-chat-stream-inner");
    const current = await inner.evaluate((el) => el.getBoundingClientRect().width);
    const viewport = page.viewportSize()!;
    await page.setViewportSize({ width: Math.round(viewport.width + width - current), height: 900 });
    await expect.poll(() => inner.evaluate((el, expectedWidth) => Math.abs(el.getBoundingClientRect().width - expectedWidth), width)).toBeLessThan(2);
    const geometry = await row.evaluate(async (element, message) => {
      const column = element.closest<HTMLElement>(".den-chat-stream-inner")!;
      const path = "/src/chat/transcript/layout/transcript-row-content-estimate.ts";
      const estimates = await import(/* @vite-ignore */ path) as typeof import("../src/chat/transcript/layout/transcript-row-content-estimate.ts");
      const spacingPath = "/src/chat/transcript/layout/transcript-spacing.ts";
      const spacing = await import(/* @vite-ignore */ spacingPath) as typeof import("../src/chat/transcript/layout/transcript-spacing.ts");
      const metrics = {
        widthPx: column.getBoundingClientRect().width,
        remPx: parseFloat(getComputedStyle(document.documentElement).fontSize),
        bodyPx: parseFloat(getComputedStyle(column).fontSize),
        spacing: spacing.transcriptSpacing(),
      };
      const estimate = estimates.transcriptRowContentEstimate({ kind: "user", key: message.id, text: message.content, contentParts: message.content_parts }, metrics, [])!;
      const rendered = element.querySelector<HTMLElement>(".bubble--user")!.getBoundingClientRect().height;
      return { estimate, rendered };
    }, tail);
    expect(geometry.estimate).toBeLessThan(150);
    expect(Math.abs(geometry.estimate - geometry.rendered)).toBeLessThan(Math.max(12, geometry.rendered * 0.25));
  }

  await readTranscriptBackTo(page, 150);
  await readTranscriptForward(page, (steps) => steps.includes(ROWS));
  await expect(row).toBeVisible();
});

modelIndependentWebE2e("prepending an older page into an expanded activity span preserves disclosure and entry position", async ({ page }) => {
  modelIndependentWebE2e.setTimeout(300_000);
  await bootstrapChatSession(page);
  const sessionId = await settledChatSessionId(page);

  // Build 160 messages so the 100-message resident tail starts inside a 4-call activity run
  // (indices 56..63, where index 60 is the first resident message in the 100-row tail).
  const base = steps(160);
  const boundaryCalls = [
    { at: 56, id: "call-boundary-0" },
    { at: 58, id: "call-boundary-1" },
    { at: 60, id: "call-boundary-2" },
    { at: 62, id: "call-boundary-3" },
  ];
  for (const { at, id } of boundaryCalls) {
    const assistantId = base[at]!.id;
    Object.assign(base[at]!, {
      role: "assistant" as const,
      content: "",
      tool_calls: [{ id, name: "read", args: { path: `${id}.ts` } }],
    });
    Object.assign(base[at + 1]!, {
      role: "tool" as const,
      content: `content of ${id}`,
      tool_result: { tool_call_id: id, assistant_message_id: assistantId, tool: "read", content: `content of ${id}` },
    });
  }
  const rows = transcriptMessages(base);
  const leadEntryKey = `${base[60]!.id}:call-boundary-2`;
  const leadKeyBefore = `activity-group:${leadEntryKey}`;
  const leadKeyAfter = `activity-group:${base[56]!.id}:call-boundary-0`;

  const olderPage = (url: URL) =>
    url.pathname.endsWith(`/v1/sessions/${sessionId}/messages`) && url.searchParams.has("before_message_id");
  let readyToScroll = false;
  let released = false;
  const releases: (() => void)[] = [];
  let markOlderHeld!: () => void;
  const olderRequested = new Promise<void>((resolve) => { markOlderHeld = resolve; });
  await page.route(olderPage, async (route: Route) => {
    if (!readyToScroll) {
      await route.abort();
      return;
    }
    if (released) {
      await route.continue();
      return;
    }
    markOlderHeld();
    await new Promise<void>((release) => { releases.push(release); });
    await route.continue().catch(() => {});
  });

  const t0 = Date.now();
  await page.addInitScript(() => {
    const original = window.fetch.bind(window);
    window.fetch = (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      if (url.includes("/messages")) console.log(`[hg] fetch ${url.replace(/^.*\/v1\//, "")}`);
      return original(input, init);
    };
  });
  await page.route((url) => url.pathname.includes("/messages"), async (route) => {
    console.log(`[hg-trace] +${Date.now() - t0}ms route ready=${readyToScroll} released=${released} ${route.request().url().replace(/^.*\/v1\//, "")}`);
    await route.fallback();
  });
  page.on("request", (req) => { if (req.url().includes("/v1/") && !req.url().includes("/events")) console.log(`[hg-trace] +${Date.now() - t0}ms request ${req.url().replace(/^.*\/v1\//, "")}`); });
  page.on("worker", (w) => console.log(`[hg-trace] worker ${w.url()}`));
  page.on("response", async (res) => {
    if (!res.url().includes(`/v1/sessions/${sessionId}`) || res.request().method() !== "GET") return;
    try {
      const body = await res.json() as { messages?: { id: string; ord?: number }[]; transcript?: { messages?: { id: string; ord?: number }[]; before_cursor?: string } };
      const list = body.messages ?? body.transcript?.messages;
      const n = list?.length;
      const tr = (body as { transcript?: Record<string, unknown> }).transcript;
      if (tr) console.log(`[hg-trace] transcript keys=${Object.keys(tr).join(",")} watermark=${String(tr.watermark)} bounds=${JSON.stringify(tr.ord_bounds)} turn_loads=${JSON.stringify(tr.turn_loads).slice(0, 600)} turn_clocks=${JSON.stringify(tr.turn_clocks).slice(0, 300)} lastseq=${String((list ?? []).at(-1) && (list!.at(-1) as { seq?: number }).seq)}`);
      if (list?.length) console.log(`[hg-trace] first=${list[0]!.id}@${list[0]!.ord} idx=${base.findIndex((b) => b.id === list[0]!.id)} b56=${base[56]!.id} b60=${base[60]!.id} keys=${Object.keys(body).join(",")}`);
      console.log(`[hg-trace] +${Date.now() - t0}ms response ${res.url().replace(/^.*\/v1\//, "")} messages=${n} before=${Boolean(body.transcript?.before_cursor)}`);
    } catch { /* not json */ }
  });
  page.on("console", (m) => { if (m.text().includes("[hg]") || m.text().includes("paging")) console.log(`[hg-trace] console ${m.text().slice(0, 300)}`); });
  await apiSeedSessionTranscript(page.request, sessionId, rows);
  await page.reload();
  await expect(liveChatStage(page).getByText("Step 160.", { exact: true })).toBeVisible({ timeout: 30_000 });
  // The transcript lays out under the opening veil, which takes the wheel until the workspace reveals.
  await expect(page.getByTestId("shell-workspace-veil")).toHaveAttribute("aria-hidden", "true", { timeout: 30_000 });
  readyToScroll = true;
  console.log(`[hg-trace] dom rows=${await scroller(page).evaluate((el) => el.querySelectorAll(".transcript-viewport-row[data-msg-id]").length)} scrollHeight=${await scroller(page).evaluate((el) => el.scrollHeight)}`);

  const spanRow = scroller(page).locator(`.transcript-viewport-row[data-msg-id="${leadKeyBefore}"]`);
  // Step inside viewport height so the top row enters view without a runway seek.
  // Bound by upward progress (not a small fixed step count) so browsers with shorter
  // per-wheel-step movement (e.g. Linux WebKit) reach the row while real stalls still fail fast.
  let stalledSteps = 0;
  for (let step = 0; step < 160 && !(await spanRow.isVisible()); step++) {
    const before = await scroller(page).evaluate((el) => el.scrollTop);
    await wheelTranscript(page, -400);
    const after = await scroller(page).evaluate((el) => el.scrollTop);
    const top = await scroller(page).evaluate((el) => [...el.querySelectorAll<HTMLElement>(".transcript-viewport-row[data-msg-id]")].slice(0, 2).map((r) => `${r.dataset.msgId}~${(r.textContent ?? "").slice(0, 24)}`).join(","));
    console.log(`[hg-trace] +${Date.now() - t0}ms wheel ${before}->${after} rows=${top}`);
    if (after <= 0) break;
    stalledSteps = after < before ? 0 : stalledSteps + 1;
    if (stalledSteps >= 3) break;
  }
  await expect(spanRow).toBeVisible();
  await olderRequested;
  const spanCard = spanRow.getByTestId("activity-span-card");
  await spanCard.locator(":scope > .den-transcript-disclosure-header").click();
  await expect(spanCard).toHaveAttribute("data-expanded", "true");
  await expect(spanCard).not.toHaveAttribute("data-animating", "true");
  const entry = scroller(page).locator(`[data-activity-entry-key="${leadEntryKey}"]`);
  await expect(entry).toBeVisible();
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));

  const topBefore = await entry.evaluate((el) => {
    const host = el.closest<HTMLElement>(".den-chat-stream")!;
    return el.getBoundingClientRect().top - host.getBoundingClientRect().top;
  });
  const response = page.waitForResponse((res) => res.url().includes(`/v1/sessions/${sessionId}/messages`) && res.url().includes("before_message_id="));
  released = true;
  for (const release of releases) release();
  await response;

  const mergedSpan = scroller(page).locator(`.transcript-viewport-row[data-msg-id="${leadKeyAfter}"] [data-testid="activity-span-card"]`);
  await expect(mergedSpan).toHaveAttribute("data-expanded", "true");
  await expect.poll(async () => {
    const topAfter = await entry.evaluate((el) => {
      const host = el.closest<HTMLElement>(".den-chat-stream")!;
      return el.getBoundingClientRect().top - host.getBoundingClientRect().top;
    });
    return Math.abs(topAfter - topBefore);
  }).toBeLessThanOrEqual(2);
  await page.unroute(olderPage);
});

