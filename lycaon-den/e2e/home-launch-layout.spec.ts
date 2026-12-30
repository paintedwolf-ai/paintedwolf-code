import { expect, type APIRequestContext, type Page, type TestInfo } from "@playwright/test";
import { bootstrapChatSession, liveChatStage, waitHarnessConnected, webE2e } from "./helpers.ts";
import { collectFrames, expectStableWorkspace, hold, observeFrames, phase, type FrameRun, type StableWorkspaceOptions } from "./frame-trace.ts";

const IDEA = "Build a tic tac game with AI I can beat";
const VIEWPORT = { width: 1500, height: 900 };

type Layout = "split" | "inline";

async function openFilesBesideChat(page: Page, layout: Layout = "split", actions: string[] = []): Promise<void> {
  await page.getByRole("region", { name: "Project context", exact: true })
    .getByRole("button", { name: "Files", exact: true }).click();
  await page.getByTestId("layout-dock-btn").click();
  await page.getByTestId(`layout-tile-${layout}`).click();
  for (const action of actions) await page.getByTestId(action).click();
  await page.getByTestId("layout-dock-btn").click();
  if (layout === "split") await expect(page.getByTestId("split-divider")).toBeVisible();
}

const ideaInput = (page: Page) => page.getByRole("textbox", { name: "Describe your idea…", exact: true });
const goHome = (page: Page) => page.getByRole("button", { name: "Painted Wolf Code", exact: true }).click();
const firstPrompt = (page: Page) => page.waitForResponse((response) =>
  response.request().method() === "POST" && /\/v1\/sessions\/[^/]+\/prompts$/.test(response.url()));

type Journey = {
  viewport?: { width: number; height: number };
  layout?: Layout;
  actions?: string[];
  /** Runs in the project before going Home. */
  prepare?: (page: Page) => Promise<void>;
  /** Runs while the held request keeps the idea pending; returns the phase the invariant starts from. */
  during?: (page: Page) => Promise<string | undefined>;
  /** Optional settled layout assertions evaluated after frame collection. */
  expectLayout?: () => Pick<StableWorkspaceOptions, "split" | "chatOrder" | "chatWidth" | "navSide">;
  /** The request held while the pending idea is on screen. */
  held: { pattern: string; method: string; phase: string; after?: "admission" };
};

/** Submits an idea from Home under a held request and checks every frame to the bound chat. */
async function launchJourney(page: Page, request: APIRequestContext, testInfo: TestInfo, journey: Journey) {
  await page.setViewportSize(VIEWPORT);
  await bootstrapChatSession(page, request);
  await openFilesBesideChat(page, journey.layout, journey.actions);
  await journey.prepare?.(page);
  await goHome(page);
  // The window narrows on Home, so the idea opens at a width the workspace never settled at.
  if (journey.viewport) await page.setViewportSize(journey.viewport);
  const admitted = journey.held.after === "admission" ? firstPrompt(page) : null;
  const release = await hold(page, journey.held.pattern, journey.held.method);
  await ideaInput(page).fill(IDEA);
  await observeFrames(page, IDEA);
  await ideaInput(page).press("Enter");

  await expect(pendingIdea(page)).toBeVisible();
  await admitted;
  await phase(page, journey.held.phase, 40);
  const from = await journey.during?.(page);
  release();
  await phase(page, "released", 1);
  await settleBound(page);
  const runs = await collectFrames(page, testInfo, "home-launch-frames");
  expectStableWorkspace(runs, { from, ...journey.expectLayout?.() });
  return runs;
}

const pendingIdea = (page: Page) => page.getByTestId("pending-send-bubble").filter({ hasText: IDEA }).first();

async function settleBound(page: Page): Promise<void> {
  await expect(liveChatStage(page).getByTestId("transcript-article-user")).toContainText(IDEA, { timeout: 60_000 });
  await expect(page.getByTestId("shell")).toHaveAttribute("data-workspace-revealed");
  await phase(page, "settled");
}

/** Counts first-prompt sends by operation so a duplicate turn is visible. */
function countPrompts(page: Page): () => number[] {
  const operations = new Map<string, number>();
  page.on("request", (request) => {
    if (request.method() !== "POST" || !/\/v1\/sessions\/[^/]+\/prompts$/.test(request.url())) return;
    const id = (request.postDataJSON() as { operation_id?: string } | null)?.operation_id ?? "";
    operations.set(id, (operations.get(id) ?? 0) + 1);
  });
  return () => [...operations.values()];
}

/** No frame shows a split, veil or the idea: Home stays. */
function expectHomeOnly(runs: FrameRun[]): void {
  expect(runs.filter((run) => !run.home || run.veil || run.split || run.messages.length > 0)).toEqual([]);
}

const RESERVATION = { pattern: "**/v1/home-starts/*", method: "PUT", phase: "reservation-held" } as const;
const BOOTSTRAP = { pattern: "**/v1/sessions/*/bootstrap", method: "GET", phase: "transcript-held", after: "admission" } as const;

webE2e("a Home idea opens in the settled split frame while its reservation is held", async ({ page, request }, testInfo) => {
  const prompts = countPrompts(page);
  await launchJourney(page, request, testInfo, {
    held: RESERVATION,
    expectLayout: () => ({ split: true, chatOrder: "right-of-stage", navSide: "left" }),
  });
  await expect(liveChatStage(page).getByTestId("transcript-article-user")).toHaveCount(1);
  expect(prompts()).toEqual([1]);
});

webE2e("a Home idea keeps its frame while the bound transcript is held", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    held: BOOTSTRAP,
    expectLayout: () => ({ split: true, chatOrder: "right-of-stage", navSide: "left" }),
  });
});

webE2e("a Home idea opens in a swapped split", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    actions: ["layout-swap-columns"],
    held: RESERVATION,
    expectLayout: () => ({ split: true, chatOrder: "left-of-stage", navSide: "left" }),
  });
});

webE2e("a Home idea opens in a mirrored split", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    actions: ["layout-toggle-orientation"],
    held: RESERVATION,
    expectLayout: () => ({ split: true, chatOrder: "left-of-stage", navSide: "right" }),
  });
});

webE2e("a Home idea opens in a swapped, mirrored split", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    actions: ["layout-swap-columns", "layout-toggle-orientation"],
    held: RESERVATION,
    expectLayout: () => ({ split: true, chatOrder: "right-of-stage", navSide: "right" }),
  });
});

webE2e("a Home idea opens inline when the workspace is inline", async ({ page, request }, testInfo) => {
  const runs = await launchJourney(page, request, testInfo, {
    layout: "inline",
    held: RESERVATION,
    expectLayout: () => ({ split: false }),
  });
  expect(runs.filter((run) => run.split)).toEqual([]);
});

webE2e("a Home idea opens in a narrow split window", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    viewport: { width: 900, height: 800 },
    held: RESERVATION,
    expectLayout: () => ({ split: true }),
  });
});

webE2e("a Home idea left for Home finishes without taking the window", async ({ page, request }, testInfo) => {
  await page.setViewportSize(VIEWPORT);
  await bootstrapChatSession(page, request);
  await openFilesBesideChat(page);
  await goHome(page);
  const admitted = firstPrompt(page);
  const release = await hold(page, RESERVATION.pattern, RESERVATION.method);
  await ideaInput(page).fill(IDEA);
  await ideaInput(page).press("Enter");
  await expect(pendingIdea(page)).toBeVisible();
  await goHome(page);
  await expect(ideaInput(page)).toBeVisible();
  await observeFrames(page, IDEA);
  release();
  await admitted;
  await phase(page, "admitted-elsewhere", 60);
  expectHomeOnly(await collectFrames(page, testInfo, "home-launch-frames"));
});

webE2e("a Home idea opens at a custom divider width", async ({ page, request }, testInfo) => {
  let customWidth = 0;
  await launchJourney(page, request, testInfo, {
    prepare: async (page) => {
      const chat = page.getByTestId("split-col-chat");
      const before = (await chat.boundingBox())?.width ?? 0;
      await page.getByTestId("split-divider").press("End");
      await expect.poll(async () => (await chat.boundingBox())?.width ?? 0).not.toBe(before);
      customWidth = (await chat.boundingBox())?.width ?? 0;
      expect(customWidth).toBeGreaterThan(0);
    },
    expectLayout: () => ({ split: true, chatWidth: customWidth }),
    held: RESERVATION,
  });
});

webE2e("a Home idea reveals a conversation column hidden in the project", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    prepare: (page) => page.getByTestId("conversation-collapse-btn").click(),
    expectLayout: () => ({ split: true }),
    held: RESERVATION,
  });
});

webE2e("a resize and a layout change during a held launch take effect at once", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    held: RESERVATION,
    during: async (page) => {
      await page.setViewportSize({ width: 1300, height: 860 });
      await page.getByTestId("layout-dock-btn").click();
      await page.getByTestId("layout-swap-columns").click();
      await page.getByTestId("layout-dock-btn").click();
      await phase(page, "changed", 20);
      return "changed";
    },
    expectLayout: () => ({ split: true, chatOrder: "left-of-stage" }),
  });
});

const companionControl = (page: Page) =>
  page.getByTestId("split-col-stage").getByRole("button", { name: "Hide context", exact: true });

webE2e("focus moved to the companion stays there when the chat binds", async ({ page, request }, testInfo) => {
  await launchJourney(page, request, testInfo, {
    held: RESERVATION,
    during: async (page) => {
      await companionControl(page).focus();
      await expect(companionControl(page)).toBeFocused();
      return undefined;
    },
  });
  await expect(companionControl(page)).toBeFocused();
});

webE2e("Stop, remove, edit on Home and a new start keep the conversation pane", async ({ page, request }, testInfo) => {
  await page.setViewportSize(VIEWPORT);
  await bootstrapChatSession(page, request);
  await openFilesBesideChat(page);
  await goHome(page);
  const prompts = countPrompts(page);
  const launch = page.getByTestId("launch-conversation");
  const pane = async () => (await launch.boundingBox()) ?? undefined;

  let release = await hold(page, RESERVATION.pattern, RESERVATION.method);
  await ideaInput(page).fill(IDEA);
  await ideaInput(page).press("Enter");
  await expect(pendingIdea(page)).toBeVisible();
  const settledPane = await pane();
  await launch.getByTestId("launch-stop").click();
  release();
  await expect(launch.getByTestId("launch-notice")).toHaveAttribute("data-blocker", "stopped");
  await expect(launch.getByTestId("pending-send-bubble")).toContainText(IDEA);
  expect(await pane()).toEqual(settledPane);

  await observeFrames(page, IDEA);
  await launch.getByTestId("launch-action-remove").click();
  await expect(ideaInput(page)).toBeVisible();
  await phase(page, "removed");
  expectHomeOnly((await collectFrames(page, testInfo, "removed-frames")).slice(-1));

  await page.unroute(RESERVATION.pattern);
  release = await hold(page, RESERVATION.pattern, RESERVATION.method);
  await ideaInput(page).fill(IDEA);
  await ideaInput(page).press("Enter");
  await launch.getByTestId("launch-stop").click();
  release();
  await expect(launch.getByTestId("launch-notice")).toHaveAttribute("data-blocker", "stopped");
  await observeFrames(page, IDEA);
  await launch.getByTestId("launch-action-edit_on_home").click();
  await expect(page.getByTestId("home-idea-input")).toHaveValue(IDEA);
  await phase(page, "edited");
  const edited = await collectFrames(page, testInfo, "edited-frames");
  expect(edited.slice(-1).filter((run) => !run.home || run.split || run.veil)).toEqual([]);
  expect(prompts()).toEqual([]);

  await page.unroute(RESERVATION.pattern);
  release = await hold(page, RESERVATION.pattern, RESERVATION.method);
  await observeFrames(page, IDEA);
  await ideaInput(page).press("Enter");
  await expect(pendingIdea(page)).toBeVisible();
  expect(await pane()).toEqual(settledPane);
  await phase(page, RESERVATION.phase, 40);
  release();
  await settleBound(page);
  expectStableWorkspace(await collectFrames(page, testInfo, "home-launch-frames"));
  expect(prompts()).toEqual([1]);
});

webE2e("a dropped reservation reply with an attachment recovers in the conversation pane", async ({ page, request }, testInfo) => {
  await page.setViewportSize(VIEWPORT);
  await bootstrapChatSession(page, request);
  await openFilesBesideChat(page);
  await goHome(page);
  const prompts = countPrompts(page);
  let dropped = 0;
  await page.route(RESERVATION.pattern, async (route) => {
    if (route.request().method() !== "PUT" || dropped > 0) return route.fallback();
    dropped++;
    // The host commits the reservation; only its reply is lost.
    await route.fetch();
    await route.abort("failed");
  });
  await ideaInput(page).fill(IDEA);
  await ideaInput(page).evaluate((element) => {
    const data = new DataTransfer();
    data.items.add(new File(["calculator notes"], "notes.txt", { type: "text/plain" }));
    element.dispatchEvent(new ClipboardEvent("paste", { clipboardData: data, bubbles: true, cancelable: true }));
  });
  await expect(page.getByTestId("home-idea-attachment-chip")).toHaveCount(1);
  await observeFrames(page, IDEA);
  await ideaInput(page).press("Enter");
  await settleBound(page);
  expectStableWorkspace(await collectFrames(page, testInfo, "home-launch-frames"));
  expect(dropped).toBe(1);
  expect(prompts()).toEqual([1]);
  const row = liveChatStage(page).getByTestId("transcript-article-user");
  await expect(row).toHaveCount(1);
  await expect(row.getByTestId("transcript-attachment-chip")).toContainText("notes.txt");
});

webE2e("a reloaded window reopens a pending launch in the conversation pane", async ({ page, request }, testInfo) => {
  await page.setViewportSize(VIEWPORT);
  await bootstrapChatSession(page, request);
  await openFilesBesideChat(page);
  await goHome(page);
  const release = await hold(page, RESERVATION.pattern, RESERVATION.method);
  await ideaInput(page).fill(IDEA);
  await ideaInput(page).press("Enter");
  await expect(pendingIdea(page)).toBeVisible();
  const before = await page.getByTestId("launch-conversation").boundingBox();

  await page.reload();
  await waitHarnessConnected(page);
  await observeFrames(page, IDEA);
  await expect(pendingIdea(page)).toBeVisible();
  expect(await page.getByTestId("launch-conversation").boundingBox()).toEqual(before);
  await phase(page, RESERVATION.phase, 40);
  release();
  await settleBound(page);
  // A reloaded page has nothing focused until the reopened launch takes focus.
  expectStableWorkspace(await collectFrames(page, testInfo, "home-launch-frames"), { coldStart: true });
});
