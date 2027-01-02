import { createHash } from "node:crypto";
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import {
  PLAN_STUB_VALID_CONTENT,
  activateProject,
  apiApprovePlan,
  apiConfig,
  apiFindHarnessProject,
  apiFireWorkflowTransition,
  apiGetBlueprint,
  apiGetWorkflowRun,
  apiTryGetActiveWorkflowRun,
  apiJson,
  apiStartWorkflowRun,
  apiUpdatePlanContent,
  liveChatStage,
  openNewChatSession,
  webE2e,
} from "./helpers.ts";
import type { Blueprint } from "../src/api/types.ts";

import { manualHarnessTools, shellWord } from "./manual-harness-tools.ts";

/** Applies the harness text scale; no argument locks the accessibility maximum. */
async function setTextScale(page: Page, scale?: number): Promise<number> {
  return page.evaluate((value) => {
    const harness = (
      window as unknown as {
        __harness?: { setTextScale(scale?: number): { textScale: number } };
      }
    ).__harness;
    return harness?.setTextScale(value).textScale ?? 53 / 17;
  }, scale);
}

/** Exercises plan writing, approval, critique, and execution with API-driven setup. */
webE2e.describe("plan full lifecycle", () => {
  async function preparePlan(page: Page, request: APIRequestContext, content = PLAN_STUB_VALID_CONTENT) {
    test.setTimeout(180_000);

    await page.goto("/");
    await page.waitForFunction(
      () =>
        (window as unknown as { __harness?: { state(): { connected: boolean } } }).__harness?.state()
          .connected === true,
      undefined,
      { timeout: 60_000 },
    );

    const project = await apiFindHarnessProject(request);
    await activateProject(page, project.id);
    const sessionId = await openNewChatSession(page);

    // The host starts a coordinator turn for expand. Ground it in the bound plan
    // before the fixture's editor write advances to human approval.
    await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
    let planRunId: string;
    try {
      const run = await apiStartWorkflowRun(request, sessionId, {
        workflow_id: "plan",
        request: "Plan a ready endpoint for the fixture project.",
        parameters: { research_depth: "none" },
      });
      expect(run.workflow_id).toBe("plan");
      // Research depth none starts directly in plan writing.
      expect(run.current_phase).toBe("expand");
      expect(run.blueprint_path).toBeTruthy();
      const blueprintPath = run.blueprint_path!;
      const writer = manualHarnessTools(request, sessionId);
      const read = await writer.invoke("command", { command: `cat ${shellWord(blueprintPath)}` });
      await writer.completed(read);

      await apiUpdatePlanContent(
        request,
        project.id,
        blueprintPath,
        content,
      );
      planRunId = run.id;
    } finally {
      await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "The plan is ready for review." });
    }
    // The bound-file write advances expand to approval asynchronously.
    await expect
      .poll(async () => (await apiGetWorkflowRun(request, planRunId)).current_phase, {
        timeout: 30_000,
      })
      .toBe("approve");
    return { project, sessionId, planRunId };
  }

  webE2e("keyboard approval requires a visible, freshly loaded plan", async ({ page, request }) => {
    let releaseInitial = () => {};
    let releaseConflict = () => {};
    const initial = new Promise<void>(resolve => { releaseInitial = resolve; });
    const conflict = new Promise<void>(resolve => { releaseConflict = resolve; });
    const draft = PLAN_STUB_VALID_CONTENT.replace("## Goal", "## Goal\n\nAlpha endpoint");
    const revision = PLAN_STUB_VALID_CONTENT.replace("## Goal", "## Goal\n\nBravo endpoint");
    const digest = (text: string) => createHash("sha256").update(text).digest("hex");
    const submissions: string[] = [];
    let heldReads = 0;
    let hold: Promise<void> | null = initial;
    await page.route("**/v1/projects/*/blueprints/*", async route => {
      if (route.request().method() !== "GET") return route.continue();
      if (!hold) {
        // The first successful read is stale. Let the host reject its digest.
        if (submissions.length) return route.continue();
        const response = await route.fetch();
        const current = await response.json() as Blueprint;
        return route.fulfill({ response, json: { ...current, content: draft, content_digest: digest(draft),
          display_content: current.display_content?.replace("Bravo endpoint", "Alpha endpoint") } });
      }
      heldReads++;
      await hold;
      await route.fulfill({ status: 500, json: { code: "internal_error", message: "offline" } });
    });
    await page.route("**/v1/projects/*/blueprints/*/approve", async route => {
      submissions.push(route.request().postDataJSON().content_digest);
      if (submissions.length === 1) hold = conflict;
      await route.continue();
    });

    const chat = liveChatStage(page);
    const card = chat.getByTestId("blueprint-card");
    const approve = card.getByTestId("blueprint-approve");
    const retry = card.getByTestId("blueprint-retry");
    const toggle = card.getByTestId("blueprint-card-toggle");
    const preview = card.locator(".markdown-body");
    const body = card.getByTestId("blueprint-card-body");
    const checkBlocked = async (previous: number) => {
      await expect(approve).toBeVisible();
      await approve.evaluate(button => {
        if (document.activeElement instanceof HTMLElement) document.activeElement.blur();
        button.focus();
      });
      await page.keyboard.press("Enter");
      await page.keyboard.press("Space");
      await expect(approve).not.toBeFocused();
      await expect(approve).toBeDisabled();
      expect(submissions).toHaveLength(previous);
    };
    try {
      const { project, planRunId } = await preparePlan(page, request, revision);
      const run = await apiGetWorkflowRun(request, planRunId);
      const current = await apiGetBlueprint(request, project.id, run.blueprint_path!);
      await chat.getByTestId("blueprint-review-close").click();
      await expect.poll(() => heldReads).toBeGreaterThan(0);
      await expect(preview).toHaveCount(0);
      await toggle.press("Enter");
      await expect(body).toHaveCount(0);
      await checkBlocked(0);
      hold = null;
      releaseInitial();
      await expect(retry).toBeVisible();
      await checkBlocked(0);

      await retry.click();
      await expect(approve).toBeEnabled();
      expect(await preview.getByText("Alpha endpoint", { exact: true }).isVisible()).toBe(true);
      expect(submissions).toHaveLength(0);
      const before = heldReads;
      await approve.press("Enter");
      await expect.poll(() => heldReads).toBeGreaterThan(before);
      expect(submissions).toEqual([digest(draft)]);
      await toggle.press("Space");
      await expect(body).toHaveCount(0);
      await checkBlocked(1);
      hold = null;
      releaseConflict();
      await expect(retry).toBeVisible();
      await checkBlocked(1);

      await retry.click();
      await expect(approve).toBeEnabled();
      expect(await preview.getByText("Bravo endpoint", { exact: true }).isVisible()).toBe(true);
      await expect(preview).not.toContainText("Alpha endpoint");
      expect(submissions).toHaveLength(1);
      await toggle.press("Enter");
      await expect(body).toHaveCount(0);
      await expect(approve).toBeEnabled();
      await approve.press("Space");
      await expect.poll(async () => (await apiGetWorkflowRun(request, planRunId)).current_phase,
        { timeout: 30_000 }).toBe("execute");
      expect(submissions).toEqual([digest(draft), digest(current.content)]);
    } finally {
      releaseInitial();
      releaseConflict();
    }
  });

  webE2e("/plan expand → approve → execute", async ({ page, request }) => {
    const { project, sessionId, planRunId } = await preparePlan(page, request);
    let run = await apiGetWorkflowRun(request, planRunId);
    expect(run.blueprint_path).toBeTruthy();
    const blueprintPath = run.blueprint_path!;
    expect(run.ui?.choice_transitions?.some((t) => t.id === "critique")).toBeTruthy();

    // Approval controls remain reachable at maximum text scale.
    await page.setViewportSize({ width: 720, height: 480 });
    expect(await setTextScale(page)).toBeCloseTo(53 / 17, 3);

    const chatStage = liveChatStage(page);
    const blueprintCard = chatStage.getByTestId("blueprint-card");
    await expect(blueprintCard).toBeVisible({ timeout: 15_000 });
    // The blueprint shows itself when it starts asking — no click needed.
    const modal = chatStage.getByTestId("blueprint-review-modal");
    await expect(modal).toBeVisible({ timeout: 15_000 });
    await expect(modal.getByTestId("files-editor-preview")).not.toContainText(
      "status: draft",
    );
    for (const viewport of [
      { width: 720, height: 480, scale: 53 / 17 },
      { width: 480, height: 640, scale: 53 / 17 },
      { width: 1280, height: 900, scale: 1 },
    ]) {
      await page.setViewportSize({ width: viewport.width, height: viewport.height });
      await setTextScale(page, viewport.scale);
      const footer = modal.locator(".den-blueprint-workspace-modal-footer");
      await expect.poll(async () => footer.evaluate((el) => {
        const modal = el.closest('[data-testid="blueprint-review-modal"]')!;
        return el.getBoundingClientRect().bottom <= modal.getBoundingClientRect().bottom + 1
          && el.scrollWidth <= el.clientWidth + 1;
      }), { message: `Footer remains inside ${viewport.width}×${viewport.height} at text scale ${viewport.scale}` }).toBe(true);
      const modalApprove = modal.getByTestId("blueprint-review-approve");
      await modalApprove.scrollIntoViewIfNeeded();
      await footer.evaluate((el) => { el.scrollTop = el.scrollHeight; });
      await expect.poll(async () => modalApprove.evaluate((el) => {
        const modal = el.closest('[data-testid="blueprint-review-modal"]')!;
        const button = el.getBoundingClientRect();
        const bounds = modal.getBoundingClientRect();
        return button.bottom <= bounds.bottom - 8 && button.top >= bounds.top;
      })).toBe(true);
    }

    // The blueprint contains the body. It needs room: the cramped viewport leaves no
    // free space for the column to hand a hidden sibling. Restored after.
    await page.setViewportSize({ width: 1280, height: 900 });
    await setTextScale(page, 1);
    const previewShare = await modal.evaluate((el) => {
      const editor = el.querySelector(".den-files-editor");
      const preview = el.querySelector('[data-testid="files-editor-preview"]');
      if (!editor || !preview) return Number.NaN;
      return preview.getBoundingClientRect().height / editor.getBoundingClientRect().height;
    });
    expect(previewShare).toBeGreaterThan(0.7);
    await page.setViewportSize({ width: 720, height: 480 });
    await setTextScale(page);

    // Open in files transfers the buffer into a foreground Files stage.
    await modal.getByTestId("blueprint-review-open-files").click();
    await expect(modal).toBeHidden();
    const filesStage = page.getByTestId("project-files-view");
    await expect(filesStage).toBeVisible();
    await expect(filesStage).toHaveClass(/project-files-view--tree-collapsed/);
    expect(
      await filesStage
        .locator(".den-files-editor-pane")
        .evaluate((element) => element.getBoundingClientRect().width),
    ).toBeGreaterThan(320);
    await expect(filesStage.getByTestId("files-editor-crumb")).toContainText(
      blueprintPath.split("/").pop() ?? blueprintPath,
    );
    await expect(page.getByTestId("shell-stage-host")).not.toHaveClass(
      /den-shell-stage-host--split/,
    );

    await page.setViewportSize({ width: 1280, height: 900 });
    await setTextScale(page, 1);
    await page.locator(`[data-session-id="${sessionId}"]`).first().click();
    const returnedChatStage = liveChatStage(page);
    const returnedCard = returnedChatStage.getByTestId("blueprint-card");
    await expect(returnedCard).toBeVisible();
    // The ask is a transcript row, not dock chrome and not a strip on the composer.
    expect(
      await returnedCard.evaluate((el) => ({
        inStream: Boolean(el.closest('[data-testid="chat-stream"]')),
        inTopDock: Boolean(el.closest(".den-chat-top-dock")),
        inComposerDock: Boolean(el.closest(".den-chat-composer-dock")),
      })),
    ).toEqual({ inStream: true, inTopDock: false, inComposerDock: false });
    // Five controls at max text scale stack instead of widening the transcript.
    const cardWidths = await returnedCard.evaluate((el) => ({
      client: el.clientWidth,
      scroll: el.scrollWidth,
    }));
    expect(cardWidths.scroll).toBeLessThanOrEqual(cardWidths.client + 1);
    await expect(returnedCard.getByTestId("blueprint-approve")).toBeVisible();

    await apiJson(request, "POST", "/harness/llm/auto", { enabled: false });
    try {
      run = await apiFireWorkflowTransition(request, run.id, "critique");
      expect(run.current_phase).toBe("review");
      const driver = manualHarnessTools(request, sessionId);
      const read = await driver.invoke("command", { command: `cat ${shellWord(blueprintPath)}` });
      await driver.completed(read);
      await driver.insert("verdicts", {
        verdict: { verdict: "APPROVED", bullets: "Scope matches the fixture endpoint." },
        cited_evidence: [{ path: blueprintPath, line: 1 }],
      });
      await expect
        .poll(async () => (await apiGetWorkflowRun(request, planRunId)).current_phase, {
          timeout: 30_000,
        })
        .toBe("approve");

      await apiApprovePlan(request, project.id, blueprintPath, planRunId);

      // An automatic reply would end the implementation at once.
      await expect
        .poll(async () => {
          const active = await apiTryGetActiveWorkflowRun(request, sessionId);
          return active?.workflow_id === "implement" && active.current_phase === "work"
            ? active
            : null;
        }, { timeout: 60_000 })
        .toBeTruthy();

      const planRun = await apiGetWorkflowRun(request, planRunId);
      expect(planRun.current_phase).toBe("execute");
    } finally {
      await apiJson(request, "POST", "/harness/llm/auto", { enabled: true, text: "Harness reply." });
    }

    const decidedCard = liveChatStage(page).getByTestId("blueprint-card");
    await expect(decidedCard.getByTestId("blueprint-card-decision")).toContainText(
      "Approved",
      { timeout: 30_000 },
    );
    await expect(decidedCard.getByTestId("blueprint-approve")).toHaveCount(0);

    const { apiUrl, token } = apiConfig();
    await expect
      .poll(async () => {
        const res = await request.get(`${apiUrl}/v1/sessions/${sessionId}/messages`, {
          headers: { Authorization: `Bearer ${token}` },
        });
        if (!res.ok()) return false;
        const body = (await res.json()) as
          | Array<{ kind?: string }>
          | { messages?: Array<{ kind?: string }> };
        const msgs = Array.isArray(body) ? body : (body.messages ?? []);
        // The supplied initial request needs no separate intake question.
        return msgs.some((m) => m.kind === "blueprint");
      }, { timeout: 15_000 })
      .toBeTruthy();
  });
});
