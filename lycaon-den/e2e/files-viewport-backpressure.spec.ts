import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { expect } from "@playwright/test";
import { openProjectFilesFixture, modelIndependentWebE2e } from "./helpers.ts";

modelIndependentWebE2e("viewport backpressure recovers while the editor remains usable", async ({ page, request }) => {
  const attempts = new Map<string, number>();
  // The page records when each interest write starts and is answered, on its own clock.
  await page.addInitScript(() => {
    const nativeFetch = window.fetch.bind(window);
    const puts: {
      url: string;
      startedAt: number;
      answeredAt?: number;
      status?: number;
      presentationId?: string;
      sequence?: number;
    }[] = [];
    Object.assign(window, { __interestPuts: puts });
    window.fetch = async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
      if (method !== "PUT" || !/\/source\/views\/[^/]+\/interests\//.test(url)) return nativeFetch(input, init);
      let presentationId: string | undefined;
      let sequence: number | undefined;
      const rawBody = typeof init?.body === "string" ? init.body : undefined;
      if (rawBody) {
        try {
          const parsed = JSON.parse(rawBody) as { presentation_id?: string; sequence?: number };
          presentationId = parsed.presentation_id;
          sequence = parsed.sequence;
        } catch {
          // Ignore non-JSON bodies.
        }
      }
      const put: {
        url: string;
        startedAt: number;
        answeredAt?: number;
        status?: number;
        presentationId?: string;
        sequence?: number;
      } = { url, startedAt: performance.now(), presentationId, sequence };
      puts.push(put);
      const response = await nativeFetch(input, init);
      put.answeredAt = performance.now();
      put.status = response.status;
      return response;
    };
  });
  await page.route("**/source/views/*/interests/*", async (route) => {
    if (route.request().method() !== "PUT") return route.continue();
    const key = route.request().url();
    const attempt = (attempts.get(key) ?? 0) + 1;
    attempts.set(key, attempt);
    if (attempt !== 1) return route.continue();
    await route.fulfill({
      status: 429,
      headers: { "Retry-After": "1" },
      contentType: "application/json",
      body: JSON.stringify({
        code: "rate_limited", message: "Temporarily busy", title: "Too many requests",
        retryable: true, tier: "non_catastrophic", scope: "session", resolution: "default",
        suggested_action: "Wait briefly and try again.",
      }),
    });
  });
  let source = "";
  await openProjectFilesFixture(page, request, {
    prefix: "viewport-backpressure",
    name: "Viewport backpressure",
    seed: (root) => {
      source = path.join(root, "editable.ts");
      writeFileSync(source, "export const original = 1;\n");
      for (let i = 0; i < 320; i++) {
        writeFileSync(path.join(root, `file-${String(i).padStart(3, "0")}.ts`), `export const value = ${i};\n`);
      }
    },
  });
  type InterestPut = {
    url: string;
    startedAt: number;
    answeredAt?: number;
    status?: number;
    presentationId?: string;
    sequence?: number;
  };
  await expect.poll(async () => {
    const recorded = await page.evaluate(() => (window as unknown as { __interestPuts: InterestPut[] }).__interestPuts);
    for (const url of new Set(recorded.map((put) => put.url))) {
      const entries = recorded.filter((put) => put.url === url);
      if (entries[0]?.status === 429 && entries[1]?.status !== undefined && entries[1].status >= 200 && entries[1].status < 300) {
        return true;
      }
    }
    return false;
  }, { timeout: 15_000 }).toBe(true);
  const puts = await page.evaluate(() => (window as unknown as { __interestPuts: InterestPut[] }).__interestPuts);
  let replays = 0;
  for (const url of new Set(puts.map((put) => put.url))) {
    const [refused, replay] = puts.filter((put) => put.url === url);
    if (!refused?.answeredAt || !replay || replay.status === undefined) continue;
    replays++;
    expect(refused.status, url).toBe(429);
    expect(replay.status, url).toBeGreaterThanOrEqual(200);
    expect(replay.status, url).toBeLessThan(300);
    // Confirm the accepted retry targeted the same interest and presentation with a valid sequence.
    expect(replay.url).toBe(refused.url);
    expect(replay.presentationId, `${url} presentation_id`).toBeTruthy();
    if (refused.presentationId) expect(replay.presentationId).toBe(refused.presentationId);
    if (refused.sequence !== undefined && replay.sequence !== undefined) {
      expect(replay.sequence).toBeGreaterThanOrEqual(refused.sequence);
    }
    // Retry-After: 1 holds the replay at least a second past the refusal; performance.now is coarsened to 0.1 ms.
    expect(replay.startedAt - refused.answeredAt, url).toBeGreaterThanOrEqual(999.9);
  }
  expect(replays).toBeGreaterThan(0);
  await page.getByTestId("files-tree-file").filter({ hasText: "editable.ts" }).click();
  const editor = page.getByTestId("files-editor-host").locator(".cm-content");
  await expect(editor).toHaveAttribute("contenteditable", "true");
  await editor.click();
  await page.keyboard.press("ControlOrMeta+Home");
  await page.keyboard.insertText("// edited after backpressure\n");
  await page.getByTestId("files-editor-save").click();
  await expect.poll(() => readFileSync(source, "utf8")).toContain("edited after backpressure");
});
