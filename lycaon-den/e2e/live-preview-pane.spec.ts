import {
  expect,
  test,
  type APIRequestContext,
} from "@playwright/test";
import {
  activateProject,
  apiSeedSessionTranscript,
  apiConfig,
  apiFindHarnessProject,
  liveChatStage,
  openNewChatSession,
  transcriptMessages,
  waitHarnessConnected,
  webE2e,
} from "./helpers.ts";

const FRAME_ONE_B64 =
  "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/2wBDAQkJCQwLDBgNDRgyIRwhMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjL/wAARCAABAAEDASIAAhEBAxEB/8QAFQABAQAAAAAAAAAAAAAAAAAAAAn/xAAUEAEAAAAAAAAAAAAAAAAAAAAA/8QAFQEBAQAAAAAAAAAAAAAAAAAAAAX/xAAUEQEAAAAAAAAAAAAAAAAAAAAA/9oADAMBAAIQAxAAAAGcP//EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAQUCf//EABQRAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQMBAT8Bf//EABQRAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQIBAT8Bf//Z";

// Valid 1x1 JPEG with a distinct COM marker so the rendered img src visibly changes on seq 4.
const FRAME_TWO_B64 =
  "/9j//gAEMjL/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/2wBDAQkJCQwLDBgNDRgyIRwhMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjL/wAARCAABAAEDASIAAhEBAxEB/8QAFQABAQAAAAAAAAAAAAAAAAAAAAn/xAAUEAEAAAAAAAAAAAAAAAAAAAAA/8QAFQEBAQAAAAAAAAAAAAAAAAAAAAX/xAAUEQEAAAAAAAAAAAAAAAAAAAAA/9oADAMBAAIQAxAAAAGcP//EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAQUCf//EABQRAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQMBAT8Bf//EABQRAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQIBAT8Bf//Z";

async function emitPreview(
  request: APIRequestContext,
  event: Record<string, unknown>,
): Promise<void> {
  const { apiUrl, token } = apiConfig();
  const response = await request.post(`${apiUrl}/harness/preview`, {
    headers: { Authorization: `Bearer ${token}` },
    data: event,
  });
  expect(response.ok(), await response.text()).toBeTruthy();
}

webE2e("den:harness — live preview pane attach / drive / end", async ({
  page,
  request,
}) => {
  test.setTimeout(120_000);
  await page.goto("/");
  await waitHarnessConnected(page);
  await page.setViewportSize({ width: 1280, height: 900 });

  const project = await apiFindHarnessProject(request);
  const { apiUrl } = apiConfig();

  await activateProject(page, project.id);
  const sessionId = await openNewChatSession(page);
  const assistantMessageId = crypto.randomUUID();
  const toolCallId = `tool-preview-${crypto.randomUUID()}`;
  await apiSeedSessionTranscript(
    request,
    sessionId,
    transcriptMessages([
      {
        id: assistantMessageId,
        role: "assistant",
        content: "",
        tool_calls: [
          {
            id: toolCallId,
            name: "capture_page",
            args: { url: "http://127.0.0.1:9/" },
          },
        ],
        created_at: "2026-08-16T12:00:00Z",
        seq: 1,
        ord: 1,
      },
      {
        id: crypto.randomUUID(),
        role: "tool",
        content: "captured",
        tool_result: {
          tool_call_id: toolCallId,
          assistant_message_id: assistantMessageId,
          tool: "capture_page",
          content: "captured",
        },
        created_at: "2026-08-16T12:00:01Z",
        seq: 2,
        ord: 1,
      },
    ]),
  );
  const activity = liveChatStage(page).getByTestId("activity-span-card");
  await expect(activity).toBeAttached({ timeout: 30_000 });
  if (!await activity.evaluate((element) => element.getAttribute("data-expanded") === "true")) {
    await activity.locator(":scope > .den-transcript-disclosure-header").click();
  }
  const tool = liveChatStage(page).locator('[data-tool="capture_page"]');
  await expect(tool).toBeAttached({ timeout: 30_000 });
  if (!await tool.evaluate((element) => element.getAttribute("data-expanded") === "true")) {
    await tool.locator(":scope > .den-transcript-disclosure-header").click();
  }
  await tool.scrollIntoViewIfNeeded();

  const watchCalls: Array<{ watching: boolean; page_id: string; status: number }> = [];
  const watchPath = `/v1/sessions/${encodeURIComponent(sessionId)}/previews/watch`;
  page.on("response", (response) => {
    if (response.request().method() !== "POST") return;
    if (new URL(response.url()).pathname !== watchPath) return;
    const body = response.request().postDataJSON() as { watching?: boolean; page_id?: string } | null;
    if (body && typeof body.watching === "boolean" && typeof body.page_id === "string") {
      watchCalls.push({ watching: body.watching, page_id: body.page_id, status: response.status() });
    }
  });

  // Attach a live page with no frame yet; the visible preview pane must acquire the watch on its own.
  await emitPreview(request, {
    op: "attach",
    session_id: sessionId,
    page_id: "page-test",
    assistant_message_id: assistantMessageId,
    tool_call_id: toolCallId,
    seq: 1,
    url: "http://127.0.0.1:9/",
    title: "Harness page",
  });

  await expect(page.getByTestId("live-preview-pane")).toBeVisible({
    timeout: 15_000,
  });
  // Observe actual page-initiated watch acquisition before any frame is sent.
  await expect.poll(() => watchCalls.length, { timeout: 15_000 }).toBeGreaterThanOrEqual(1);
  expect(watchCalls[0]).toMatchObject({ watching: true, page_id: "page-test" });
  expect(watchCalls[0]!.status).toBeGreaterThanOrEqual(200);
  expect(watchCalls[0]!.status).toBeLessThan(300);

  for (const event of [
    {
      op: "frame",
      session_id: sessionId,
      page_id: "page-test",
      assistant_message_id: assistantMessageId,
      tool_call_id: toolCallId,
      seq: 2,
      mime: "image/jpeg",
      jpeg_b64: FRAME_ONE_B64,
    },
    {
      op: "action",
      session_id: sessionId,
      page_id: "page-test",
      assistant_message_id: assistantMessageId,
      tool_call_id: toolCallId,
      seq: 3,
      action: { label: "click · #go", target: "#go", x: 10, y: 10, w: 40, h: 16 },
    },
  ]) {
    await emitPreview(request, event);
  }

  await expect(page.getByTestId("live-preview-action")).toContainText("click");
  await expect(page.getByTestId("live-preview-status")).toHaveAttribute(
    "data-status",
    /live|busy/,
  );

  const stageImg = page.getByTestId("live-preview-stage").locator("img");
  await expect(stageImg).toBeVisible({ timeout: 15_000 });
  await expect.poll(() => stageImg.getAttribute("src"), { timeout: 15_000 }).toContain(FRAME_ONE_B64);

  // Frame replacement while watching must reach Den and must not trigger a duplicate watch acquire.
  await emitPreview(request, {
    op: "frame",
    session_id: sessionId,
    page_id: "page-test",
    assistant_message_id: assistantMessageId,
    tool_call_id: toolCallId,
    seq: 4,
    mime: "image/jpeg",
    jpeg_b64: FRAME_TWO_B64,
  });
  await expect.poll(() => stageImg.getAttribute("src"), { timeout: 15_000 }).toContain(FRAME_TWO_B64);
  expect(watchCalls.map((c) => ({ watching: c.watching, page_id: c.page_id }))).toEqual([
    { watching: true, page_id: "page-test" },
  ]);

  // Driving state is busy while the driver controls the page, then returns to live.
  await emitPreview(request, {
      op: "state",
      session_id: sessionId,
      page_id: "page-test",
      assistant_message_id: assistantMessageId,
      tool_call_id: toolCallId,
      seq: 5,
      idle: false,
  });
  await expect(page.getByTestId("live-preview-status")).toHaveAttribute(
    "data-status",
    "busy",
  );
  await emitPreview(request, {
      op: "state",
      session_id: sessionId,
      page_id: "page-test",
      assistant_message_id: assistantMessageId,
      tool_call_id: toolCallId,
      seq: 6,
      idle: true,
  });
  await expect(page.getByTestId("live-preview-status")).toHaveAttribute(
    "data-status",
    "live",
  );

  await emitPreview(request, {
      op: "detach",
      session_id: sessionId,
      page_id: "page-test",
      assistant_message_id: assistantMessageId,
      tool_call_id: toolCallId,
      seq: 7,
  });

  // The source session remains in place as ended. Its final visual must not
  // collapse to the blank idle pane while the recording is attached below it.
  await expect(page.getByTestId("live-preview-status")).toHaveAttribute(
    "data-status",
    "ended",
    { timeout: 15_000 },
  );
  await expect(page.getByTestId("live-preview-stage").locator("img")).toBeVisible({
    timeout: 15_000,
  });
  // Detach must release the page's watch with an exact [acquire, release] sequence and no duplicate acquire.
  await expect
    .poll(() => watchCalls.map((c) => ({ watching: c.watching, page_id: c.page_id })), { timeout: 15_000 })
    .toEqual([
      { watching: true, page_id: "page-test" },
      { watching: false, page_id: "page-test" },
    ]);
  for (const call of watchCalls) {
    expect(call.status).toBeGreaterThanOrEqual(200);
    expect(call.status).toBeLessThan(300);
  }

  // Unauthenticated watch must fail (security: same bearer channel).
  const denied = await request.post(
    `${apiUrl}/v1/sessions/${sessionId}/previews/watch`,
    {
      headers: { "Content-Type": "application/json" },
      data: { watching: true, page_id: "page-test" },
    },
  );
  expect(denied.ok()).toBeFalsy();
});
