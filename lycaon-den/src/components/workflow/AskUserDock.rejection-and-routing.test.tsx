import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { WorkflowFeedbackMeta, WorkflowRun } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient, type ClientStubs } from "../../test/client-fixture.ts";
import { askUserDockMeta } from "../../workflow/workflow-feedback-model.ts";
import { AskUserDock, type AskUserDockSubmitFn } from "./AskUserDock.tsx";

const base = {
  sessionId: "sess-1",
  runId: "run-1",
  runRevision: 7,
};

function makeRun(overrides: Partial<WorkflowRun> = {}): WorkflowRun {
  return {
    id: "run-1",
    session_id: "sess-1",
    workflow_id: "wf-1",
    workflow_version: "1",
    status: "running",
    revision: 8,
    created_at: "2026-12-29T00:00:00Z",
    updated_at: "2026-12-29T00:00:00Z",
    ...overrides,
  } as WorkflowRun;
}

function makeClient(overrides: ClientStubs = {}): LycaonClient {
  return stubClient({
    resolveWorkflowFeedback: vi.fn().mockResolvedValue({}),
    resolveWorkflowDecision: vi.fn().mockResolvedValue({}),
    resolveWorkflowSecret: vi.fn().mockResolvedValue({}),
    getActiveWorkflowRun: vi.fn().mockResolvedValue(makeRun()),
    ...overrides,
  });
}

describe("AskUserDock decision routing and rejection handling", () => {
  it("does not send a single_choice decision without options (no transcript entry) as text feedback", async () => {
    // Ordinary workflow decision with no matching transcript entry arrives as
    // single_choice with no options from askUserDockMeta.
    const meta = askUserDockMeta(
      {
        phase_id: "decide-1",
        prompt: "Approve deployment?",
        response_type: "single_choice",
      },
      undefined,
    );
    expect(meta).toBeDefined();

    const c = makeClient({
      resolveWorkflowFeedback: vi.fn().mockRejectedValue(
        new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"),
      ),
      resolveWorkflowDecision: vi.fn().mockResolvedValue({}),
    });
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;

    render(() => (
      <AskUserDock
        meta={meta!}
        client={c}
        {...base}
        onResolved={onResolved}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    await expect(submit!("approve")).resolves.toBe(true);
    expect(c.resolveWorkflowFeedback).not.toHaveBeenCalled();
    expect(c.resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "decide-1", {
      expected_revision: 7,
      choices: ["approve"],
    });
    expect(onResolved).toHaveBeenCalledTimes(1);
  });

  it("keeps the draft, reports answered-elsewhere, clears optimistic stamp, and refreshes the run on feedback_not_pending with a transcript entry", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      id: "sess-1",
      project_id: "proj-1",
      title: "Test",
      status: "idle",
      created_at: "2026-12-29T00:00:00Z",
      updated_at: "2026-12-29T00:00:00Z",
    } as never);
    const meta: WorkflowFeedbackMeta = {
      phase_id: "ask-1",
      prompt: "Provide context",
      response_type: "text",
    };
    store.actions.upsertMessage({
      id: "msg-ask-1",
      role: "assistant",
      content: "Provide context",
      workflow_run_id: "run-1",
      workflow_feedback: meta,
    } as never);

    const refreshedRun = makeRun({ revision: 9, status: "running" });
    const c = makeClient({
      resolveWorkflowFeedback: vi.fn().mockRejectedValue(
        new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"),
      ),
      getActiveWorkflowRun: vi.fn().mockResolvedValue(refreshedRun),
    });
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;

    const { getByTestId } = render(() => (
      <AskUserDock
        meta={meta}
        client={c}
        {...base}
        entryKey="msg-ask-1"
        appStore={store}
        onResolved={onResolved}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    // Must return false so the composer keeps the user's draft.
    await expect(submit!("my unsent explanation")).resolves.toBe(false);
    expect(onResolved).not.toHaveBeenCalled();
    // Optimistic answer on transcript row must be cleared.
    const row = store.state.messages.find((m) => m.id === "msg-ask-1");
    expect(row?.workflow_feedback?.answer).toBeUndefined();
    expect(row?.workflow_feedback?.resolved_by).toBeUndefined();
    // Error banner must inform the user that the question is no longer open.
    expect(getByTestId("workflow-feedback-error").textContent).toMatch(/no longer open/i);
    expect(getByTestId("workflow-feedback-error").textContent).not.toMatch(/already answered/i);
    // Run must be refreshed.
    await waitFor(() => {
      expect(c.getActiveWorkflowRun).toHaveBeenCalledWith("sess-1");
      expect(store.state.activeWorkflowRun?.revision).toBe(9);
    });
  });

  it("keeps the draft and refreshes the run after a non-409 rejection", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      id: "sess-1",
      project_id: "proj-1",
      title: "Test",
      status: "idle",
      created_at: "2026-12-29T00:00:00Z",
      updated_at: "2026-12-29T00:00:00Z",
    } as never);
    const refreshedRun = makeRun({ revision: 10 });
    const c = makeClient({
      resolveWorkflowDecision: vi.fn().mockRejectedValue(new Error("temporary failure")),
      getActiveWorkflowRun: vi.fn().mockResolvedValue(refreshedRun),
    });
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;

    const { getByTestId } = render(() => (
      <AskUserDock
        meta={{
          phase_id: "decide-2",
          prompt: "Choose strategy",
          response_type: "single_choice",
          options: ["fast", "safe"],
        }}
        client={c}
        {...base}
        appStore={store}
        onResolved={onResolved}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    await expect(submit!("safe")).resolves.toBe(false);
    expect(onResolved).not.toHaveBeenCalled();
    expect(getByTestId("workflow-feedback-error").textContent).toContain("temporary failure");
    await waitFor(() => {
      expect(c.getActiveWorkflowRun).toHaveBeenCalledWith("sess-1");
      expect(store.state.activeWorkflowRun?.revision).toBe(10);
    });
  });

  it("clears the secret field on feedback_not_pending without reporting it as accepted, and refreshes the run", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      id: "sess-1",
      project_id: "proj-1",
      title: "Test",
      status: "idle",
      created_at: "2026-12-29T00:00:00Z",
      updated_at: "2026-12-29T00:00:00Z",
    } as never);
    const refreshedRun = makeRun({ revision: 11 });
    const c = makeClient({
      resolveWorkflowSecret: vi.fn().mockRejectedValue(
        new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"),
      ),
      getActiveWorkflowRun: vi.fn().mockResolvedValue(refreshedRun),
    });
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;

    const { getByTestId } = render(() => (
      <AskUserDock
        meta={{
          phase_id: "secret-1",
          prompt: "Enter API key",
          response_type: "secret",
          secret: { name: "API_KEY", scope: "chat" },
        }}
        client={c}
        {...base}
        appStore={store}
        onResolved={onResolved}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    const input = getByTestId("workflow-secret-input").querySelector("input") as HTMLInputElement;
    expect(input).toBeTruthy();
    fireEvent.input(input, { target: { value: "super-secret-value" } });
    expect(input.value).toBe("super-secret-value");

    // Must NOT report as accepted (false, not true / "keep-draft"), MUST clear secret field.
    await expect(submit!("")).resolves.toBe(false);
    expect(input.value).toBe("");
    expect(onResolved).not.toHaveBeenCalled();
    expect(getByTestId("workflow-feedback-error").textContent).toMatch(/no longer open/i);
    expect(getByTestId("workflow-feedback-error").textContent).not.toMatch(/already answered/i);
    expect(getByTestId("workflow-feedback-error").textContent).not.toMatch(/draft was kept/i);
    await waitFor(() => {
      expect(c.getActiveWorkflowRun).toHaveBeenCalledWith("sess-1");
      expect(store.state.activeWorkflowRun?.revision).toBe(11);
    });
  });

  it("omits 'Your draft was kept' when a choice-only submission (empty composer) gets feedback_not_pending", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      id: "sess-1",
      project_id: "proj-1",
      title: "Test",
      status: "idle",
      created_at: "2026-12-29T00:00:00Z",
      updated_at: "2026-12-29T00:00:00Z",
    } as never);
    const c = makeClient({
      resolveWorkflowDecision: vi.fn().mockRejectedValue(
        new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"),
      ),
      getActiveWorkflowRun: vi.fn().mockResolvedValue(makeRun({ revision: 12 })),
    });
    const onAnsweredElsewhere = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;

    const { getByLabelText, getByTestId } = render(() => (
      <AskUserDock
        meta={{
          phase_id: "decide-empty-draft",
          prompt: "Pick one",
          response_type: "single_choice",
          options: ["alpha", "beta"],
        }}
        client={c}
        {...base}
        appStore={store}
        onAnsweredElsewhere={onAnsweredElsewhere}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    fireEvent.click(getByLabelText("alpha"));
    await expect(submit!("")).resolves.toBe(false);
    const text = getByTestId("workflow-feedback-error").textContent ?? "";
    expect(text).toMatch(/no longer open/i);
    expect(text).not.toMatch(/already answered/i);
    expect(text).not.toMatch(/draft was kept/i);
    expect(onAnsweredElsewhere).toHaveBeenCalledWith(text);
  });

  it("drops a stale rejection notice when the dock moves to a different question before submission settles", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      id: "sess-1",
      project_id: "proj-1",
      title: "Test",
      status: "idle",
      created_at: "2026-12-29T00:00:00Z",
      updated_at: "2026-12-29T00:00:00Z",
    } as never);
    let rejectFirst!: (err: unknown) => void;
    const resolveWorkflowFeedback = vi.fn(
      () => new Promise<void>((_res, rej) => { rejectFirst = rej; }),
    );
    const c = makeClient({ resolveWorkflowFeedback });
    const onAnsweredElsewhere = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;
    const [phaseId, setPhaseId] = createSignal("question-1");

    const { queryByTestId } = render(() => (
      <AskUserDock
        meta={{
          phase_id: phaseId(),
          prompt: `Question ${phaseId()}`,
          response_type: "text",
        }}
        client={c}
        {...base}
        appStore={store}
        onAnsweredElsewhere={onAnsweredElsewhere}
        registerSubmit={(fn) => {
          submit = fn;
        }}
      />
    ));

    const pending = submit!("answer for question 1");
    setPhaseId("question-2");
    flush();

    rejectFirst(new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"));
    await expect(pending).resolves.toBe(false);
    expect(queryByTestId("workflow-feedback-error")).toBeNull();
    expect(onAnsweredElsewhere).not.toHaveBeenCalled();
  });

  it.each(["accepted", "rejected"])("offers neither the secret nor the notice of the last question to the next one when its answer is %s late", async (outcome) => {
    let accept!: () => void;
    let reject!: (err: unknown) => void;
    const c = makeClient({
      resolveWorkflowSecret: vi.fn(() => new Promise<void>((res, rej) => { accept = res; reject = rej; })),
    });
    const onAnsweredElsewhere = vi.fn();
    const onResolved = vi.fn();
    let submit: AskUserDockSubmitFn | undefined;
    const [phaseId, setPhaseId] = createSignal("secret-1");
    const { getByTestId, queryByTestId } = render(() => (
      <AskUserDock
        meta={{
          phase_id: phaseId(), prompt: `Token ${phaseId()}`, response_type: "secret",
          secret: { name: "API_KEY", scope: "chat" },
        }}
        client={c}
        {...base}
        onResolved={onResolved}
        onAnsweredElsewhere={onAnsweredElsewhere}
        registerSubmit={(fn) => { submit = fn; }}
      />
    ));
    const input = () => getByTestId("workflow-secret-input").querySelector("input") as HTMLInputElement;
    fireEvent.input(input(), { target: { value: "first-value" } });
    flush();
    const pending = submit!("");
    setPhaseId("secret-2");
    flush();

    if (outcome === "accepted") accept();
    else reject(new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"));
    await pending;
    flush();
    expect(input().value).toBe("");
    expect(queryByTestId("workflow-feedback-error")).toBeNull();
    expect(onAnsweredElsewhere).not.toHaveBeenCalled();
    expect(onResolved).not.toHaveBeenCalled();
  });
});
