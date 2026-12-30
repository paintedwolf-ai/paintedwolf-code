import { expect, test } from "@playwright/test";
import { e2eChord } from "./shortcuts.ts";
import {
  activateProject,
  apiFindHarnessProject,
  apiPostPrompt,
  liveChatStage,
  openNewChatSession,
  waitHarnessConnected,
  webE2e,
} from "./helpers.ts";

const NEEDLE = "FIND_HARNESS_NEEDLE_42";

type Harness = {
  llm: {
    manual: () => Promise<unknown>;
    pending: (ms?: number) => Promise<unknown>;
    respond: (body: { text: string }) => Promise<unknown>;
  };
};

/**
 * In-view find on the chat transcript via Mod+F.
 * den:harness:test defaults LYCAON_LLM_MANUAL=1; seed via API + scripted reply.
 */
webE2e("den:harness — transcript in-view find next prev escape", async ({ page, request }) => {
  test.skip(
    process.env.LYCAON_LLM_MANUAL !== "1",
    "harness find smoke expects LYCAON_LLM_MANUAL=1 (den:harness:test default)",
  );
  test.setTimeout(180_000);

  await page.goto("/");
  await waitHarnessConnected(page);

  const project = await apiFindHarnessProject(request);
  await activateProject(page, project.id);
  const sessionId = await openNewChatSession(page);

  await page.evaluate(async () => {
    const h = (window as unknown as { __harness: Harness }).__harness;
    await h.llm.manual();
  });

  const promptRes = await apiPostPrompt(request, sessionId, {
    text: `please remember ${NEEDLE} in this chat`,
  });
  expect(promptRes.ok(), await promptRes.text()).toBeTruthy();

  await page.evaluate(async (needle) => {
    const h = (window as unknown as { __harness: Harness }).__harness;
    await h.llm.pending(60_000);
    await h.llm.respond({ text: `ack ${needle}` });
  }, NEEDLE);

  await expect(page.getByText(NEEDLE).first()).toBeVisible({ timeout: 60_000 });

  await liveChatStage(page).getByTestId("chat-stream").click({ timeout: 15_000 });
  await page.keyboard.press(e2eChord("Mod+F").press);

  const findInput = page.getByTestId("find-bar-input");
  await expect(findInput).toBeVisible({ timeout: 30_000 });
  // Chat-scoped Find docks above the composer, not the Shell top host.
  await expect(page.getByTestId("find-bar-host-composer")).toBeVisible();
  await expect(page.getByTestId("find-bar-host")).toHaveCount(0);
  await findInput.fill(NEEDLE);
  const findCount = page.getByTestId("find-bar-count");
  await expect(findCount).toHaveText(/^1 of 2$/, { timeout: 30_000 });
  await expect(page.locator('span[data-den-find-mark="1"]')).toHaveCount(2, {
    timeout: 30_000,
  });

  const dock = liveChatStage(page).getByTestId("composer-chrome-stack");
  await expect(dock).toBeVisible();
  await expect(dock.getByTestId("find-bar-host-composer")).toBeVisible();

  const activeMarkContext = async () =>
    page.locator('span[data-den-find-mark="1"].den-find-mark--active').evaluate((el) => {
      const markRect = el.getBoundingClientRect();
      const cx = markRect.left + markRect.width / 2;
      const cy = markRect.top + markRect.height / 2;
      const articles = [...document.querySelectorAll<HTMLElement>('[data-testid^="transcript-article-"]')];
      const hostArticle = articles.find((article) => {
        const box = article.getBoundingClientRect();
        return cx >= box.left && cx <= box.right && cy >= box.top && cy <= box.bottom;
      });
      return {
        index: el.getAttribute("data-den-find-index"),
        articleTestId: hostArticle?.getAttribute("data-testid") ?? "",
        articleText: hostArticle?.textContent ?? "",
      };
    });

  // Initial hit is active over the user prompt message.
  await expect.poll(activeMarkContext).toMatchObject({
    index: "0",
    articleTestId: "transcript-article-user",
  });
  expect((await activeMarkContext()).articleText).toContain(`please remember ${NEEDLE}`);

  // Forward navigation advances active mark to the assistant reply message.
  await page.keyboard.press(e2eChord("Mod+G").press);
  await expect(findCount).toHaveText(/^2 of 2$/);
  await expect.poll(activeMarkContext).toMatchObject({
    index: "1",
    articleTestId: "transcript-article-assistant",
  });
  expect((await activeMarkContext()).articleText).toContain(`ack ${NEEDLE}`);

  // Reverse navigation returns active mark to the user prompt message.
  await page.keyboard.press(e2eChord("Mod+Shift+G").press);
  await expect(findCount).toHaveText(/^1 of 2$/);
  await expect.poll(activeMarkContext).toMatchObject({
    index: "0",
    articleTestId: "transcript-article-user",
  });
  expect((await activeMarkContext()).articleText).toContain(`please remember ${NEEDLE}`);

  await page.keyboard.press("Escape");
  await expect(page.getByTestId("find-bar")).toHaveCount(0);
  await expect(page.locator('span[data-den-find-mark="1"]')).toHaveCount(0);
});
