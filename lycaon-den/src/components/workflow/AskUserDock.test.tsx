import { createSignal, flush, Show } from "solid-js";
import { stubClient } from "../../test/client-fixture.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { stockBindingId } from "../../contributions/stock-frame-test.ts";
import { render, fireEvent, screen } from "@solidjs/testing-library";
import { AskUserDock } from "./AskUserDock.tsx";
import { Composer } from "../chatview/Composer.tsx";
import { resetDispatcherForTests } from "../../shortcuts/dispatcher.ts";
import { assertNamedControl } from "../../test/controls.ts";
import type { AskUserDockSubmitFn } from "./AskUserDock.tsx";
import type { LycaonClient } from "../../api/client.ts";
import type { Message, WorkflowFeedbackMeta } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { setShortcutPlatformForTests } from "../../shortcuts/platform.ts";
import { LycaonApiError } from "../../api/http.ts";
import {
  resetShortcutPrefsForTests,
  saveShortcutOverride,
} from "../../settings/system/shortcut-prefs.ts";
import {
  resetComposerDraftsForTests,
  setComposerDraft,
} from "../../chat/composer/composer-drafts.ts";

afterEach(() => {
  resetDispatcherForTests();
  resetShortcutPrefsForTests();
  setShortcutPlatformForTests(null);
  resetComposerDraftsForTests();
});

function client(overrides: Partial<LycaonClient> = {}): LycaonClient {
  return stubClient({
    resolveWorkflowFeedback: vi.fn().mockResolvedValue({}),
    resolveWorkflowDecision: vi.fn().mockResolvedValue({}),
    resolveWorkflowSecret: vi.fn().mockResolvedValue({}),
    getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
    getSessionArtifact: vi.fn().mockResolvedValue(new Blob(["x"], { type: "image/png" })),
    ...overrides,
  });
}

const base = {
  sessionId: "sess-1",
  runId: "run-1",
  runRevision: 7,
};

function lastReady(reported: boolean[]): boolean | undefined {
  return reported[reported.length - 1];
}

function feedbackStore(meta: WorkflowFeedbackMeta, messageId = "fb-msg") {
  const appStore = createAppStore();
  const row: Message = {
    id: messageId,
    role: "system", origin: "host" as const, authority: "system" as const, trust_tier: "trusted" as const,
    kind: "workflow_feedback",
    content: meta.prompt,
    workflow_run_id: base.runId,
    workflow_feedback: { ...meta },
    created_at: new Date().toISOString(),
  };
  appStore.actions.upsertMessage(row);
  return { appStore, messageId };
}

describe("AskUserDock", () => {
  it.each(["button", "keyboard"])("submits secret responses through the protected endpoint by %s", async (method) => {
    const c = client();
    const meta: WorkflowFeedbackMeta = {
      phase_id: "secret-1",
      prompt: "Provide the registry token",
      response_type: "secret",
      purpose: "secret",
      secret: { name: "Registry token", purpose: "Authenticate publishing", scope: "chat" },
    };
    const { getByLabelText, getByTestId } = render(() => (
      <AskUserDock meta={meta} client={c} {...base} />
    ));
    const input = getByLabelText("Registry token") as HTMLInputElement;
    expect(input.type).toBe("password");
    fireEvent.input(input, { target: { value: "x" } });
    expect(getByTestId("workflow-secret-policy").textContent).toBe(
      "Available only to this chat · No agent-use deadline",
    );

    const visibility = assertNamedControl(
      screen.getByTestId("workflow-secret-visibility"),
      "button",
    );
    expect(visibility.getAttribute("aria-pressed")).toBe("false");
    fireEvent.click(visibility);
    flush();
    expect(input.type).toBe("text");
    expect(visibility.getAttribute("aria-pressed")).toBe("true");
    fireEvent.click(visibility);
    flush();
    expect(input.type).toBe("password");

    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(input, { key: "Enter", ...composition });
      expect(c.resolveWorkflowSecret).not.toHaveBeenCalled();
      expect(c.resolveWorkflowFeedback).not.toHaveBeenCalled();
    }
    if (method === "button") {
      fireEvent.click(
        assertNamedControl(screen.getByTestId("workflow-secret-submit"), "button"),
      );
    } else {
      fireEvent.input(input, { target: { value: "updated fixture" } });
      fireEvent.keyDown(input, { key: "Enter" });
      fireEvent.keyDown(input, { key: "Enter" });
    }

    await vi.waitFor(() => expect(c.resolveWorkflowSecret).toHaveBeenCalledWith(
      "run-1",
      "secret-1",
      { expected_revision: 7, secret_value: method === "keyboard" ? "updated fixture" : "x" },
    ));
    expect(c.resolveWorkflowSecret).toHaveBeenCalledTimes(1);
    expect(c.resolveWorkflowFeedback).not.toHaveBeenCalled();
    expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();
  });

  it("shows project persistence and the agent-use deadline before a secret is entered", () => {
    const meta: WorkflowFeedbackMeta = {
      phase_id: "secret-project",
      prompt: "Provide the deployment key",
      response_type: "secret",
      purpose: "secret",
      secret: {
        name: "Deployment key",
        purpose: "Publish releases",
        scope: "project",
        agent_use_ttl_ms: 86_400_000,
      },
    };
    const { getByTestId, getByText } = render(() => (
      <AskUserDock meta={meta} client={client()} {...base} />
    ));
    expect(getByText("Publish releases")).toBeTruthy();
    expect(getByTestId("workflow-secret-policy").textContent).toBe(
      "Available to later chats in this project · Agent use ends in 1 day",
    );
  });

  it("text mode has no options node and no remaining countdown", () => {
    const meta: WorkflowFeedbackMeta = {
		phase_id: "ask-1",
		prompt: "What scope?",
		response_type: "text",
	};
    const { getByTestId, queryByTestId } = render(() => (
      <AskUserDock meta={meta} client={client()} {...base} />
    ));
    expect(getByTestId("ask-user-dock").getAttribute("data-response-type")).toBe("text");
    expect(getByTestId("workflow-feedback-prompt").textContent).toContain("What scope?");
    expect(queryByTestId("workflow-feedback-option")).toBeNull();
    expect(queryByTestId("workflow-feedback-submit")).toBeNull();
    expect(queryByTestId("workflow-feedback-remaining")).toBeNull();
  });

  it("single option click selects only and does not resolve", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick one",
      response_type: "single_choice",
      options: ["red", "blue"],
      allow_other: true,
    };
    const { getByLabelText, queryByTestId } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    expect(queryByTestId("workflow-feedback-submit")).toBeNull();
    fireEvent.click(getByLabelText("blue"));
    expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();
    await submit!("");
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "pick", {
      expected_revision: 7,
      choices: ["blue"],
    });
  });

  it("hint switches to the Send step once an option is picked", () => {
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick one",
      response_type: "single_choice",
      options: ["red", "blue"],
      allow_other: true,
    };
    const { getByTestId, getByLabelText } = render(() => (
      <AskUserDock meta={meta} client={client()} {...base} />
    ));
    const hint = () => getByTestId("ask-user-dock-hint").textContent;
    const beforeChoice = hint();
    expect(beforeChoice).toContain("Enter");
    fireEvent.click(getByLabelText("blue"));
    flush();
    // A choice changes what the hint asks for next.
    expect(hint()).not.toBe(beforeChoice);
    expect(hint()).toContain("Enter");
  });

  it("hint follows the live platform binding for Send", async () => {
    setShortcutPlatformForTests("macos");
    await saveShortcutOverride(stockBindingId("composer-send"), "Mod+Enter");
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick one",
      response_type: "single_choice",
      options: ["red", "blue"],
      allow_other: true,
    };
    const { getByTestId } = render(() => (
      <AskUserDock meta={meta} client={client()} {...base} />
    ));
    expect(
      getByTestId("ask-user-dock-hint").textContent,
    ).toContain("⌘Enter");
  });

  it("single Other send resolves via registerSubmit", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick one",
      response_type: "single_choice",
      options: ["red", "blue"],
      allow_other: true,
    };
    render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    expect(submit).toBeTypeOf("function");
    await submit!("green");
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "pick", {
      expected_revision: 7,
      choices: ["green"],
    });
  });

  it("does not rebase an answer when the ask revision is stale", async () => {
    const revisionConflict = new LycaonApiError(
      "workflow run revision conflict",
      409,
      "workflow_revision_conflict",
    );
    const resolveWorkflowDecision = vi
      .fn()
      .mockRejectedValueOnce(revisionConflict)
      .mockResolvedValueOnce({});
    const c = client({
      resolveWorkflowDecision,
      getActiveWorkflowRun: vi.fn().mockResolvedValue({
        id: "run-1",
        session_id: "sess-1",
        status: "running",
        revision: 8,
        ui: {
          pending_feedback: {
            phase_id: "pick",
            prompt: "Pick one",
          },
        },
      }),
    });
    let submit: AskUserDockSubmitFn | undefined;
    const { getByLabelText } = render(() => (
      <AskUserDock
        meta={{
          phase_id: "pick",
          prompt: "Pick one",
          response_type: "single_choice",
          options: ["red", "blue"],
        }}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    fireEvent.click(getByLabelText("blue"));
    await expect(submit!("")).resolves.toBe(false);
    expect(resolveWorkflowDecision).toHaveBeenCalledWith(
      "run-1",
      "pick",
      { expected_revision: 7, choices: ["blue"] },
    );
    expect(resolveWorkflowDecision).toHaveBeenCalledTimes(1);
  });

  it("leaves a stale dock open with an actionable error", async () => {
    const resolveWorkflowDecision = vi.fn().mockRejectedValue(
      new LycaonApiError(
        "workflow run revision conflict",
        409,
        "workflow_revision_conflict",
      ),
    );
    const onResolved = vi.fn();
    const c = client({
      resolveWorkflowDecision,
      getActiveWorkflowRun: vi.fn().mockResolvedValue({
        id: "run-1",
        session_id: "sess-1",
        status: "running",
        revision: 8,
      }),
    });
    let submit: AskUserDockSubmitFn | undefined;
    const { getByLabelText } = render(() => (
      <AskUserDock
        meta={{
          phase_id: "pick",
          prompt: "Pick one",
          response_type: "single_choice",
          options: ["red", "blue"],
        }}
        client={c}
        {...base}
        onResolved={onResolved}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    fireEvent.click(getByLabelText("blue"));
    await expect(submit!("")).resolves.toBe(false);
    expect(resolveWorkflowDecision).toHaveBeenCalledTimes(1);
    expect(onResolved).not.toHaveBeenCalled();
  });

  it("multi toggles plus Send commits choices", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick some",
      response_type: "multi_choice",
      options: ["Host API", "Den UI", "Docs"],
    };
    const { getByLabelText, queryByTestId } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    expect(queryByTestId("workflow-feedback-submit")).toBeNull();
    fireEvent.click(getByLabelText("Host API"));
    fireEvent.click(getByLabelText("Den UI"));
    expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();
    await submit!("");
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "pick", {
      expected_revision: 7,
      choices: ["Host API", "Den UI"],
    });
  });

  it("multi Send with Other appends typed choice", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick some",
      response_type: "multi_choice",
      options: ["red", "blue"],
      allow_other: true,
    };
    const { getByLabelText } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    fireEvent.click(getByLabelText("red"));
    await submit!("green");
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "pick", {
      expected_revision: 7,
      choices: ["red", "green"],
    });
  });

  it("text Send resolves via resolveWorkflowFeedback", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "ask-1",
      prompt: "Scope?",
      response_type: "text",
    };
    const { appStore, messageId } = feedbackStore(meta);
    render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        appStore={appStore}
        entryKey={messageId}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    await submit!("ship MVP");
    expect(c.resolveWorkflowFeedback).toHaveBeenCalledWith("run-1", "ask-1", {
      expected_revision: 7,
      response: "ship MVP",
    });
    expect(appStore.state.messages[0]?.workflow_feedback?.answer).toBe("ship MVP");
  });

  it("compare image click selects only and does not resolve", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "compare",
      prompt: "Pick a variant",
      response_type: "single_choice",
      purpose: "compare",
      artifact_ids: ["art-1", "art-2"],
    };
    const { findByTestId, queryByTestId } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    expect(queryByTestId("workflow-feedback-submit")).toBeNull();
    const grid = await findByTestId("workflow-feedback-compare-grid");
    expect(grid.querySelectorAll("[data-testid=workflow-feedback-artifact]").length).toBe(2);
    expect(
      grid.querySelectorAll("[data-testid=workflow-feedback-compare-label]").length,
    ).toBe(2);
    const radios = grid.querySelectorAll(
      "input[type=radio][name=ask-user-dock-artifact-compare]",
    );
    expect(radios.length).toBe(2);
    fireEvent.change(radios[1]!);
    expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();
    await submit!("");
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "compare", {
      expected_revision: 7,
      choices: ["B"],
    });
  });

  it("multi-artifact review with response_type text renders non-selectable gallery and submits composer text", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "review-text",
      prompt: "Look these over and provide feedback",
      response_type: "text",
      purpose: "review",
      artifact_ids: ["art-1", "art-2", "art-3"],
    };
    const { findByTestId } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    const grid = await findByTestId("workflow-feedback-compare-grid");
    expect(grid.querySelectorAll("[data-testid=workflow-feedback-artifact]").length).toBe(3);
    expect(grid.querySelectorAll("input[type=radio]").length).toBe(0);
    expect(grid.classList.contains("den-workflow-feedback-card-compare-grid--trio")).toBe(true);

    await submit!("Looks good but make the gates smaller");
    expect(c.resolveWorkflowFeedback).toHaveBeenCalledWith("run-1", "review-text", {
      expected_revision: 7,
      response: "Looks good but make the gates smaller",
      secrets: undefined,
    });
    expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();
  });

  it("multi-artifact review with single_choice renders non-selectable gallery with review choices rail", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "review-choice",
      prompt: "Review these 3 designs",
      response_type: "single_choice",
      purpose: "review",
      options: ["Approve", "Request changes", "Reject"],
      artifact_ids: ["art-1", "art-2", "art-3"],
    };
    const { findByTestId, getByLabelText } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    const grid = await findByTestId("workflow-feedback-compare-grid");
    expect(grid.querySelectorAll("[data-testid=workflow-feedback-artifact]").length).toBe(3);
    expect(grid.querySelectorAll("input[type=radio]").length).toBe(0);

    const approveRadio = getByLabelText("Approve");
    fireEvent.click(approveRadio);
    await submit!("");
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "review-choice", {
      expected_revision: 7,
      choices: ["Approve"],
      secrets: undefined,
    });
  });

  it("reports answer-ready on select, clears on unselect and unmount", () => {
    const ready: boolean[] = [];
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick some",
      response_type: "multi_choice",
      options: ["red", "blue"],
      allow_other: true,
    };
    const { getByLabelText, unmount } = render(() => (
      <AskUserDock
        meta={meta}
        client={client()}
        {...base}
        onAnswerReadyChange={(v) => ready.push(v)}
      />
    ));
    expect(lastReady(ready)).toBe(false);
    fireEvent.click(getByLabelText("red"));
    flush();
    expect(lastReady(ready)).toBe(true);
    fireEvent.click(getByLabelText("red"));
    flush();
    expect(lastReady(ready)).toBe(false);
    fireEvent.click(getByLabelText("blue"));
    flush();
    expect(lastReady(ready)).toBe(true);
    unmount();
    expect(lastReady(ready)).toBe(false);
  });

  it("text mode never reports answer-ready — composer text drives Send", () => {
    const ready: boolean[] = [];
    render(() => (
      <AskUserDock
        meta={{ phase_id: "ask-1", prompt: "Scope?", response_type: "text" }}
        client={client()}
        {...base}
        onAnswerReadyChange={(v) => ready.push(v)}
      />
    ));
    expect(ready.every((v) => v === false)).toBe(true);
  });

  it("compare selection reports answer-ready", async () => {
    const ready: boolean[] = [];
    const meta: WorkflowFeedbackMeta = {
      phase_id: "compare",
      prompt: "Pick a variant",
      response_type: "single_choice",
      purpose: "compare",
      artifact_ids: ["art-1", "art-2"],
    };
    const { findByTestId } = render(() => (
      <AskUserDock
        meta={meta}
        client={client()}
        {...base}
        onAnswerReadyChange={(v) => ready.push(v)}
      />
    ));
    const grid = await findByTestId("workflow-feedback-compare-grid");
    expect(lastReady(ready)).toBe(false);
    fireEvent.change(
      grid.querySelectorAll("input[type=radio][name=ask-user-dock-artifact-compare]")[0]!,
    );
    flush();
    expect(lastReady(ready)).toBe(true);
  });

  it("empty composer submit is a no-op for text mode", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    render(() => (
      <AskUserDock
        meta={{ phase_id: "ask-1", prompt: "?", response_type: "text" }}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    expect(await submit!("")).toBe(false);
    expect(c.resolveWorkflowFeedback).not.toHaveBeenCalled();
  });

  it("minimize retracts the dock to its head strip and expand restores it", () => {
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick",
      prompt: "Pick one\nof these",
      response_type: "single_choice",
      options: ["red", "blue"],
    };
    const { getByTestId, queryByTestId } = render(() => (
      <AskUserDock meta={meta} client={client()} {...base} />
    ));
    const dock = getByTestId("ask-user-dock");
    expect(dock.hasAttribute("data-minimized")).toBe(false);

    fireEvent.click(getByTestId("ask-user-dock-minimize"));
    flush();
    expect(dock.hasAttribute("data-minimized")).toBe(true);
    expect(queryByTestId("ask-user-dock-minimize")).toBeNull();
    // The body stays mounted so a selection survives the round trip.
    expect(queryByTestId("workflow-feedback-prompt")).not.toBeNull();
    expect(getByTestId("ask-user-dock-expand").textContent).toContain(
      "Pick one of these",
    );

    fireEvent.click(getByTestId("ask-user-dock-expand"));
    flush();
    expect(dock.hasAttribute("data-minimized")).toBe(false);
    expect(queryByTestId("ask-user-dock-expand")).toBeNull();
  });

  it("minimized state is controlled when the caller controls it", () => {
    const seen: boolean[] = [];
    const { getByTestId } = render(() => (
      <AskUserDock
        meta={{ phase_id: "ask-1", prompt: "?", response_type: "text" }}
        client={client()}
        {...base}
        minimized={false}
        onMinimizedChange={(next) => seen.push(next)}
      />
    ));
    fireEvent.click(getByTestId("ask-user-dock-minimize"));
    flush();
    expect(seen).toEqual([true]);
    // Caller kept it false, so the dock stays expanded.
    expect(getByTestId("ask-user-dock").hasAttribute("data-minimized")).toBe(false);
  });

  it("a rejected composer Send re-opens a minimized dock", async () => {
    let submit: AskUserDockSubmitFn | undefined;
    const { getByTestId } = render(() => (
      <AskUserDock
        meta={{
          phase_id: "pick",
          prompt: "Pick one",
          response_type: "single_choice",
          options: ["red", "blue"],
        }}
        client={client()}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    fireEvent.click(getByTestId("ask-user-dock-minimize"));
    flush();
    expect(getByTestId("ask-user-dock").hasAttribute("data-minimized")).toBe(true);
    expect(await submit!("")).toBe(false);
    flush();
    expect(getByTestId("ask-user-dock").hasAttribute("data-minimized")).toBe(false);
  });

  const choiceMeta: WorkflowFeedbackMeta = {
    phase_id: "pick",
    prompt: "Pick one",
    response_type: "single_choice",
    options: ["red", "blue"],
  };

  it("the rail points at the composer until a draft exists, then says what Send does", () => {
    const { getByTestId } = render(() => (
      <AskUserDock meta={choiceMeta} client={client()} {...base} />
    ));
    const dock = getByTestId("ask-user-dock");
    expect(dock.hasAttribute("data-composer-armed")).toBe(false);

    setComposerDraft("sess-1", "all of the above");
    flush();
    expect(dock.hasAttribute("data-composer-armed")).toBe(true);
  });

  it("a draft arms the dock and supersedes the options it overrides", () => {
    const { getByTestId, container, queryByTestId } = render(() => (
      <AskUserDock meta={choiceMeta} client={client()} {...base} />
    ));
    const dock = getByTestId("ask-user-dock");
    const options = container.querySelector(".den-ask-user-dock-options")!;
    expect(dock.hasAttribute("data-composer-armed")).toBe(false);
    expect(options.classList.contains("den-ask-user-dock-superseded")).toBe(false);
    expect(queryByTestId("ask-user-dock")!.querySelector(".den-ask-user-dock-hint"))
      .not.toBeNull();

    setComposerDraft("sess-1", "all of the above");
    flush();
    expect(dock.hasAttribute("data-composer-armed")).toBe(true);
    expect(options.classList.contains("den-ask-user-dock-superseded")).toBe(true);
    // The rail carries the instruction once armed.
    expect(container.querySelector(".den-ask-user-dock-hint")).toBeNull();
  });

  it("multi says the typed answer joins the picked options rather than replacing them", () => {
    const { getByTestId, container } = render(() => (
      <AskUserDock
        meta={{ ...choiceMeta, response_type: "multi_choice", allow_other: true }}
        client={client()}
        {...base}
      />
    ));
    setComposerDraft("sess-1", "and green");
    flush();
    expect(getByTestId("ask-user-redirect-rail").textContent).toContain(
      "adds what you typed",
    );
    // Multi appends, so its options are not superseded.
    expect(
      container
        .querySelector(".den-ask-user-dock-options")!
        .classList.contains("den-ask-user-dock-superseded"),
    ).toBe(false);
  });

  it("text mode has no rail — the composer is the only answer path", () => {
    const { queryByTestId } = render(() => (
      <AskUserDock
        meta={{ phase_id: "ask-1", prompt: "Scope?", response_type: "text" }}
        client={client()}
        {...base}
      />
    ));
    expect(queryByTestId("ask-user-redirect-rail")).toBeNull();
  });

  it("compare Other text resolves the ask — the documented way to say neither", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    render(() => (
      <AskUserDock
        meta={{
          phase_id: "compare",
          prompt: "Pick a variant",
          response_type: "single_choice",
          purpose: "compare",
          artifact_ids: ["art-1", "art-2"],
          allow_other: true,
        }}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    expect(await submit!("neither — go warmer")).toBe(true);
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "compare", {
      expected_revision: 7,
      choices: ["neither — go warmer"],
    });
  });

  it("rejects undeclared free text when allow_other is false or omitted while preserving selection and accepting declared option", async () => {
    for (const allowOtherValue of [false, undefined] as const) {
      const c = client();
      let submit: AskUserDockSubmitFn | undefined;
      const meta: WorkflowFeedbackMeta = {
        phase_id: "pick",
        prompt: "Choose one",
        response_type: "single_choice",
        options: ["Fast", "Thorough"],
        ...(allowOtherValue !== undefined ? { allow_other: allowOtherValue } : {}),
      };
      const { getByLabelText, unmount } = render(() => (
        <AskUserDock
          meta={meta}
          client={c}
          {...base}
          registerSubmit={(fn) => {
            submit = fn;
          }}
        />
      ));
      fireEvent.click(getByLabelText("Fast"));
      // Undeclared text must be rejected without calling the API.
      expect(await submit!("custom-mode")).toBe(false);
      expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();

      // Typed declared option conflicting with the selected radio requires disambiguation.
      expect(await submit!("  thorough  ")).toBe(false);
      expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();

      // Matching typed declared option (case/whitespace insensitive) submits canonical option.
      expect(await submit!("  fast  ")).toBe(true);
      expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "pick", {
        expected_revision: 7,
        choices: ["Fast"],
      });
      unmount();
    }
  });

  it("deduplicates typed declared option in multi_choice and rejects undeclared text when allow_other is disallowed", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const meta: WorkflowFeedbackMeta = {
      phase_id: "pick-multi",
      prompt: "Select targets",
      response_type: "multi_choice",
      options: ["Linux", "macOS"],
      allow_other: false,
    };
    const { getByLabelText } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    fireEvent.click(getByLabelText("Linux"));
    // Undeclared text rejected without API call.
    expect(await submit!("Solaris")).toBe(false);
    expect(c.resolveWorkflowDecision).not.toHaveBeenCalled();

    // Typing an already-checked declared option deduplicates cleanly.
    expect(await submit!("  linux ")).toBe(true);
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "pick-multi", {
      expected_revision: 7,
      choices: ["Linux"],
    });
  });

  it("blocks workflow answers with unsupported staged attachments before API call while allowing independent protected secret submission", async () => {
    const c = client();
    let submit: AskUserDockSubmitFn | undefined;
    const { unmount } = render(() => (
      <AskUserDock
        meta={{
          phase_id: "ask-text",
          prompt: "Explain scope",
          response_type: "text",
        }}
        client={c}
        {...base}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));
    expect(await submit!("my answer", undefined, true)).toBe(false);
    expect(c.resolveWorkflowFeedback).not.toHaveBeenCalled();
    // After removing attachments, the same answer succeeds.
    expect(await submit!("my answer", undefined, false)).toBe(true);
    expect(c.resolveWorkflowFeedback).toHaveBeenCalledWith("run-1", "ask-text", {
      expected_revision: 7,
      response: "my answer",
    });
    unmount();

    // Independent protected secret field submission is NOT blocked by staged composer attachments
    // because it returns "keep-draft" and preserves the composer draft and attachments.
    const cSecret = client();
    let secretSubmit: AskUserDockSubmitFn | undefined;
    const secretView = render(() => (
      <AskUserDock
        meta={{
          phase_id: "ask-secret",
          prompt: "Provide API token",
          response_type: "secret",
          secret: { name: "API_TOKEN", purpose: "auth", scope: "project" },
        }}
        client={cSecret}
        {...base}
        registerSubmit={(fn) => {
          secretSubmit = fn;
        }}
      />
    ));
    const secretInput = secretView.getByLabelText("API_TOKEN") as HTMLInputElement;
    fireEvent.input(secretInput, { target: { value: "s3cr3t-val" } });
    expect(await secretSubmit!("unrelated draft", undefined, true)).toBe("keep-draft");
    expect(cSecret.resolveWorkflowSecret).toHaveBeenCalledWith("run-1", "ask-secret", {
      expected_revision: 7,
      secret_value: "s3cr3t-val",
    });
  });

  it.each([
    {
      name: "feedback_not_pending",
      err: new LycaonApiError("feedback no longer pending", 409, "feedback_not_pending"),
      expectedOk: false,
      expectedResolvedCalls: 0,
    },
    {
      name: "ordinary transport failure",
      err: new LycaonApiError("temporary server failure", 500, "internal_error"),
      expectedOk: false,
      expectedResolvedCalls: 0,
    },
  ])("preserves an authoritative host event with identical answer and resolved_by on $name", async ({ err, expectedOk, expectedResolvedCalls }) => {
    let rejectSubmit!: (reason: unknown) => void;
    const pendingSubmit = new Promise<never>((_, rej) => { rejectSubmit = rej; });
    const c = client({ resolveWorkflowFeedback: vi.fn(() => pendingSubmit) });
    const meta: WorkflowFeedbackMeta = { phase_id: "ask-same", prompt: "Scope?", response_type: "text" };
    const { appStore, messageId } = feedbackStore(meta, "fb-same");
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;
    render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        appStore={appStore}
        entryKey={messageId}
        onResolved={onResolved}
        registerSubmit={(fn) => { submit = fn; }}
      />
    ));

    const inFlight = submit!("ship MVP");
    expect(appStore.state.messages[0]?.workflow_feedback?.answer).toBe("ship MVP");
    expect(appStore.state.messages[0]?.workflow_feedback?.resolved_by).toBe("user");

    // Authoritative host event arrives confirming identical answer & resolved_by at a newer seq.
    const current = appStore.state.messages[0]!;
    appStore.actions.upsertMessage({
      ...current,
      seq: (current.seq ?? 0) + 1,
      workflow_feedback: {
        ...current.workflow_feedback!,
        answer: "ship MVP",
        resolved_by: "user",
      },
    });

    rejectSubmit(err);
    await expect(inFlight).resolves.toBe(expectedOk);
    expect(onResolved).toHaveBeenCalledTimes(expectedResolvedCalls);
    expect(appStore.state.messages[0]?.workflow_feedback?.answer).toBe("ship MVP");
    expect(appStore.state.messages[0]?.workflow_feedback?.resolved_by).toBe("user");
  });

  it.each([
    {
      name: "feedback_not_pending",
      err: new LycaonApiError("feedback no longer pending", 409, "feedback_not_pending"),
      expectedOk: false,
      expectedResolvedCalls: 0,
    },
    {
      name: "ordinary transport failure",
      err: new LycaonApiError("temporary server failure", 500, "internal_error"),
      expectedOk: false,
      expectedResolvedCalls: 0,
    },
  ])("preserves an authoritative host event with a different answer on $name", async ({ err, expectedOk, expectedResolvedCalls }) => {
    let rejectSubmit!: (reason: unknown) => void;
    const pendingSubmit = new Promise<never>((_, rej) => { rejectSubmit = rej; });
    const c = client({ resolveWorkflowFeedback: vi.fn(() => pendingSubmit) });
    const meta: WorkflowFeedbackMeta = { phase_id: "ask-diff", prompt: "Scope?", response_type: "text" };
    const { appStore, messageId } = feedbackStore(meta, "fb-diff");
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;
    render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        appStore={appStore}
        entryKey={messageId}
        onResolved={onResolved}
        registerSubmit={(fn) => { submit = fn; }}
      />
    ));

    const inFlight = submit!("local draft");
    const current = appStore.state.messages[0]!;
    appStore.actions.upsertMessage({
      ...current,
      seq: (current.seq ?? 0) + 1,
      workflow_feedback: {
        ...current.workflow_feedback!,
        answer: "host settled answer",
        resolved_by: "coordinator",
      },
    });

    rejectSubmit(err);
    await expect(inFlight).resolves.toBe(expectedOk);
    expect(onResolved).toHaveBeenCalledTimes(expectedResolvedCalls);
    expect(appStore.state.messages[0]?.workflow_feedback?.answer).toBe("host settled answer");
    expect(appStore.state.messages[0]?.workflow_feedback?.resolved_by).toBe("coordinator");
  });

  it("rolls back the local optimistic stamp on ordinary failure without a host event and allows retry", async () => {
    const resolveWorkflowFeedback = vi
      .fn()
      .mockRejectedValueOnce(new LycaonApiError("temporary failure", 500, "internal_error"))
      .mockResolvedValueOnce({});
    const c = client({ resolveWorkflowFeedback });
    const meta: WorkflowFeedbackMeta = { phase_id: "ask-retry", prompt: "Scope?", response_type: "text" };
    const { appStore, messageId } = feedbackStore(meta, "fb-retry");
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;
    render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        appStore={appStore}
        entryKey={messageId}
        onResolved={onResolved}
        registerSubmit={(fn) => { submit = fn; }}
      />
    ));

    await expect(submit!("first attempt")).resolves.toBe(false);
    expect(appStore.state.messages[0]?.workflow_feedback?.answer).toBeUndefined();
    expect(appStore.state.messages[0]?.workflow_feedback?.resolved_by).toBeUndefined();
    expect(onResolved).not.toHaveBeenCalled();

    await expect(submit!("retry attempt")).resolves.toBe(true);
    expect(appStore.state.messages[0]?.workflow_feedback?.answer).toBe("retry attempt");
    expect(appStore.state.messages[0]?.workflow_feedback?.resolved_by).toBe("user");
    expect(onResolved).toHaveBeenCalledTimes(1);
    expect(resolveWorkflowFeedback).toHaveBeenCalledTimes(2);
  });

  it("rolls back the local optimistic stamp without accepting when feedback is no longer pending without a host event", async () => {
    const c = client({
      resolveWorkflowFeedback: vi
        .fn()
        .mockRejectedValueOnce(new LycaonApiError("no longer pending", 409, "feedback_not_pending")),
    });
    const meta: WorkflowFeedbackMeta = { phase_id: "ask-closed", prompt: "Scope?", response_type: "text" };
    const { appStore, messageId } = feedbackStore(meta, "fb-closed");
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;
    render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        appStore={appStore}
        entryKey={messageId}
        onResolved={onResolved}
        registerSubmit={(fn) => { submit = fn; }}
      />
    ));

    await expect(submit!("stale local answer")).resolves.toBe(false);
    expect(appStore.state.messages[0]?.workflow_feedback?.answer).toBeUndefined();
    expect(appStore.state.messages[0]?.workflow_feedback?.resolved_by).toBeUndefined();
    expect(onResolved).not.toHaveBeenCalled();
  });

  it("retains secret draft for retry on ordinary failure and clears it without accepting when no longer pending", async () => {
    const resolveWorkflowSecret = vi
      .fn()
      .mockRejectedValueOnce(new LycaonApiError("temporary failure", 500, "internal_error"))
      .mockRejectedValueOnce(new LycaonApiError("no longer pending", 409, "feedback_not_pending"));
    const c = client({ resolveWorkflowSecret });
    const onResolved = vi.fn();
    const meta: WorkflowFeedbackMeta = {
      phase_id: "secret-err",
      prompt: "Provide the registry token",
      response_type: "secret",
      purpose: "secret",
      secret: { name: "Registry token", purpose: "Authenticate publishing", scope: "chat" },
    };
    const { getByLabelText } = render(() => (
      <AskUserDock meta={meta} client={c} {...base} onResolved={onResolved} />
    ));

    const input = getByLabelText("Registry token") as HTMLInputElement;
    fireEvent.input(input, { target: { value: "tok-123" } });
    flush();
    const submitBtn = assertNamedControl(screen.getByTestId("workflow-secret-submit"), "button");
    fireEvent.click(submitBtn);
    await vi.waitFor(() => expect(resolveWorkflowSecret).toHaveBeenCalledTimes(1));
    await vi.waitFor(() => expect((submitBtn as HTMLButtonElement).disabled).toBe(false));
    expect(onResolved).not.toHaveBeenCalled();
    expect(input.value).toBe("tok-123");

    fireEvent.click(submitBtn);
    await vi.waitFor(() => expect(resolveWorkflowSecret).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(input.value).toBe(""));
    expect(onResolved).not.toHaveBeenCalled();
  });

  it("blocks Enter from unrelated pane checkboxes/radios while allowing owned choice controls and explicit secret submission", async () => {
    const choiceClient = client();
    let choiceSubmit: AskUserDockSubmitFn | undefined;
    const [choiceReady, setChoiceReady] = createSignal(false);
    const [choiceTarget, setChoiceTarget] = createSignal<
      ((target: EventTarget | null) => boolean) | null
    >(null);
    const [showPaneA, setShowPaneA] = createSignal(true);

    const paneBClient = client();
    let paneBSubmit: AskUserDockSubmitFn | undefined;
    const [paneBReady, setPaneBReady] = createSignal(false);
    const [paneBTarget, setPaneBTarget] = createSignal<
      ((target: EventTarget | null) => boolean) | null
    >(null);

    const view = render(() => (
      <div>
        <Show when={showPaneA()}>
          <section data-testid="pane-a">
            <AskUserDock
              meta={{
                phase_id: "phase-a",
                prompt: "Pick mode A",
                response_type: "single_choice",
                options: ["Canary", "Full"],
              }}
              client={choiceClient}
              sessionId="sess-a"
              runId="run-a"
              runRevision={3}
              registerSubmit={(fn) => { choiceSubmit = fn; }}
              onAnswerReadyChange={setChoiceReady}
              onChoiceEnterTargetChange={(fn) => setChoiceTarget(() => fn)}
            />
            <Composer
              sidecarStatus="connected"
              sessionId="sess-a"
              projectId="proj-a"
              askPending
              askAnswerReady={choiceReady()}
              askChoiceEnterTarget={choiceTarget()}
              onSend={async (payload) => {
                if (!choiceSubmit) return false;
                const res = await choiceSubmit(payload.text ?? "", payload.secrets);
                return res === "keep-draft" ? false : res;
              }}
            />
          </section>
        </Show>
        <section data-testid="pane-b">
          <AskUserDock
            meta={{
              phase_id: "phase-b",
              prompt: "Pick mode B",
              response_type: "single_choice",
              options: ["Alpha", "Beta"],
            }}
            client={paneBClient}
            sessionId="sess-b"
            runId="run-b"
            runRevision={5}
            registerSubmit={(fn) => { paneBSubmit = fn; }}
            onAnswerReadyChange={setPaneBReady}
            onChoiceEnterTargetChange={(fn) => setPaneBTarget(() => fn)}
          />
          <Composer
            sidecarStatus="connected"
            sessionId="sess-b"
            projectId="proj-b"
            askPending
            askAnswerReady={paneBReady()}
            askChoiceEnterTarget={paneBTarget()}
            onSend={async (payload) => {
              if (!paneBSubmit) return false;
              const res = await paneBSubmit(payload.text ?? "", payload.secrets);
              return res === "keep-draft" ? false : res;
            }}
          />
        </section>
        <aside>
          <input type="checkbox" data-testid="foreign-checkbox" />
          <input type="radio" name="foreign-group" data-testid="foreign-radio" />
        </aside>
      </div>
    ));
    flush();

    const paneARadios = view.getByTestId("pane-a").querySelectorAll('input[type="radio"]');
    const paneBRadios = view.getByTestId("pane-b").querySelectorAll('input[type="radio"]');
    fireEvent.click(paneARadios[0]!);
    fireEvent.click(paneBRadios[1]!);
    flush();

    // Unrelated checkbox and radio in a second pane must not submit either armed Ask.
    fireEvent.keyDown(view.getByTestId("foreign-checkbox"), { key: "Enter", code: "Enter", bubbles: true, cancelable: true });
    fireEvent.keyDown(view.getByTestId("foreign-radio"), { key: "Enter", code: "Enter", bubbles: true, cancelable: true });
    await Promise.resolve();
    expect(choiceClient.resolveWorkflowDecision).not.toHaveBeenCalled();
    expect(paneBClient.resolveWorkflowDecision).not.toHaveBeenCalled();

    // Disposing pane A does not disarm pane B; Enter on pane B's owned choice submits pane B once.
    setShowPaneA(false);
    flush();
    fireEvent.keyDown(paneBRadios[1]!, { key: "Enter", code: "Enter", bubbles: true, cancelable: true });
    await Promise.resolve();
    expect(choiceClient.resolveWorkflowDecision).not.toHaveBeenCalled();
    expect(paneBClient.resolveWorkflowDecision).toHaveBeenCalledTimes(1);
    expect(paneBClient.resolveWorkflowDecision).toHaveBeenCalledWith("run-b", "phase-b", {
      expected_revision: 5,
      choices: ["Beta"],
      secrets: undefined,
    });
  });

  it("never arms secret phases for unrelated checkbox Enter while preserving explicit secret submit", async () => {
    const secretClient = client();
    let secretSubmit: AskUserDockSubmitFn | undefined;
    const [secretReady, setSecretReady] = createSignal(false);
    const [secretTarget, setSecretTarget] = createSignal<
      ((target: EventTarget | null) => boolean) | null
    >(null);
    const dummyValue = "dummy-value-only";

    const view = render(() => (
      <div>
        <AskUserDock
          meta={{
            phase_id: "phase-secret",
            prompt: "Provide dummy input",
            response_type: "secret",
            purpose: "secret",
            secret: { name: "Dummy input", purpose: "Test stub", scope: "chat" },
          }}
          client={secretClient}
          sessionId="sess-secret"
          runId="run-secret"
          runRevision={4}
          registerSubmit={(fn) => { secretSubmit = fn; }}
          onAnswerReadyChange={setSecretReady}
          onChoiceEnterTargetChange={(fn) => setSecretTarget(() => fn)}
        />
        <Composer
          sidecarStatus="connected"
          sessionId="sess-secret"
          projectId="proj-secret"
          askPending
          askAnswerReady={secretReady()}
          askChoiceEnterTarget={secretTarget()}
          onSend={async (payload) => {
            if (!secretSubmit) return false;
            const res = await secretSubmit(payload.text ?? "", payload.secrets);
            return res === "keep-draft" ? false : res;
          }}
        />
        <aside>
          <input type="checkbox" data-testid="secret-foreign-checkbox" />
        </aside>
      </div>
    ));
    flush();

    const input = view.getByLabelText("Dummy input") as HTMLInputElement;
    fireEvent.input(input, { target: { value: dummyValue } });
    flush();

    // Unrelated checkbox Enter must never submit a staged secret.
    fireEvent.keyDown(view.getByTestId("secret-foreign-checkbox"), {
      key: "Enter",
      code: "Enter",
      bubbles: true,
      cancelable: true,
    });
    await Promise.resolve();
    expect(secretClient.resolveWorkflowSecret).not.toHaveBeenCalled();

    // Explicit Enter in the protected input still submits once.
    fireEvent.keyDown(input, { key: "Enter", code: "Enter", bubbles: true, cancelable: true });
    await Promise.resolve();
    expect(secretClient.resolveWorkflowSecret).toHaveBeenCalledTimes(1);
    expect(secretClient.resolveWorkflowSecret).toHaveBeenCalledWith("run-secret", "phase-secret", {
      expected_revision: 4,
      secret_value: dummyValue,
    });
  });
});
