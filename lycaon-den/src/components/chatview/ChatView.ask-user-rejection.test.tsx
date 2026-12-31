import { render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { PendingFeedback, WorkflowRun } from "../../api/types.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { ChatTabChromeProvider } from "../../chat/composer/chat-tab-chrome.tsx";
import { resetTurnOutcomesForTests } from "../../chat/recovery/turn-outcome.ts";
import { resetNoticeActionSinksForTest } from "../../notices/notice-actions.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { syncChatPrefsFromSnapshot } from "../../settings/chat/chat-prefs.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { stubClient, type ClientStubs } from "../../test/client-fixture.ts";
import { pressComposerKey, typeDraft } from "../../test/composer-view-fixture.tsx";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { ChatView } from "./ChatView.tsx";

const SESSION = "sess-1";
const PROJECT = "proj-1";

function workflowRun(revision: number, pendingFeedback?: PendingFeedback): WorkflowRun {
  return {
    id: "run-1",
    session_id: SESSION,
    project_id: PROJECT,
    workflow_id: "plan",
    workflow_version: "1.0.0",
    revision,
    status: "running",
    current_phase: "work",
    start_message_id: "ask-1",
    created_at: "t",
    updated_at: "t",
    ui: {
      current_phase_label: "Working",
      ...(pendingFeedback ? { pending_feedback: pendingFeedback } : {}),
    },
  };
}

function mountChat(clientStubs: ClientStubs) {
  setLycaonClientForTest(stubClient(clientStubs));
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  appStore.actions.setCurrentSession({
    mode: "agent" as const,
    started: true,
    root_session_id: SESSION,
    id: SESSION,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: PROJECT,
    workspace_path: "/tmp/p",
    posture: "build",
    status: "idle",
    created_at: "t",
    activity_at: "t",
    updated_at: "t",
  });
  flush();
  const [surfaceActive] = createSignal(true);
  const onSend = vi.fn(async () => true);
  render(() => (
    <ChatTabChromeProvider sessionKey={SESSION}>
      <ChatView
        appStore={appStore}
        recents={createRecentsStore()}
        projects={mockProjectsStore([wireProject("/tmp/p", PROJECT)])}
        projectId={PROJECT}
        projectDir="/tmp/p"
        sessionId={SESSION}
        hasInitialPrompt={false}
        surfaceActive={surfaceActive()}
        onOpenWorker={() => {}}
        onOpenFiles={() => {}}
        onSend={onSend}
        onStop={() => {}}
      />
    </ChatTabChromeProvider>
  ));
  const composer = () => screen.getByTestId("chat-composer") as HTMLTextAreaElement;
  const setWorkflow = (active?: WorkflowRun) => {
    appStore.actions.setWorkflowState(SESSION, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: active,
      workflowRuns: active ? [active] : [],
      workflowCatalog: [],
      blueprints: [],
    });
    flush();
  };
  return { appStore, composer, setWorkflow, onSend };
}

beforeEach(() => {
  syncChatPrefsFromSnapshot();
  resetTurnOutcomesForTests();
  resetNoticeActionSinksForTest();
});

afterEach(() => {
  setLycaonClientForTest(null);
});

describe("ChatView mounted composer AskUserDock rejection flows", () => {
  it("retries with the refreshed revision after a workflow_revision_conflict when workflowRuns holds the older revision", async () => {
    const pending: PendingFeedback = {
      phase_id: "decide-1",
      prompt: "Choose strategy",
      response_type: "single_choice",
      options: ["fast", "safe"],
    };
    const resolveWorkflowDecision = vi
      .fn()
      .mockRejectedValueOnce(
        new LycaonApiError("workflow run revision conflict", 409, "workflow_revision_conflict"),
      )
      .mockResolvedValueOnce({});
    const getActiveWorkflowRun = vi
      .fn()
      .mockResolvedValue(workflowRun(4, pending));

    const { appStore, composer, setWorkflow } = mountChat({
      resolveWorkflowDecision,
      getActiveWorkflowRun,
    });
    // Seed both activeWorkflowRun and workflowRuns with revision 3.
    setWorkflow(workflowRun(3, pending));

    typeDraft(composer(), "safe");
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });

    // First attempt used revision 3 and kept the draft; refresh moved activeWorkflowRun to revision 4.
    await waitFor(() => expect(getActiveWorkflowRun).toHaveBeenCalledWith(SESSION));
    await waitFor(() => expect(appStore.state.activeWorkflowRun?.revision).toBe(4));
    await waitFor(() => expect(screen.getByTestId("workflow-feedback-error")).toBeTruthy());
    expect(composer().value).toBe("safe");
    expect(resolveWorkflowDecision).toHaveBeenNthCalledWith(1, "run-1", "decide-1", {
      expected_revision: 3,
      choices: ["safe"],
    });

    // Retry must use revision 4 (not stale revision 3 from workflowRuns) and succeed.
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    await waitFor(() => expect(resolveWorkflowDecision).toHaveBeenCalledTimes(2));
    expect(resolveWorkflowDecision).toHaveBeenNthCalledWith(2, "run-1", "decide-1", {
      expected_revision: 4,
      choices: ["safe"],
    });
    await waitFor(() => expect(composer().value).toBe(""));
  });

  it("keeps the draft and shows an explanation after the dock closes when the question was answered elsewhere", async () => {
    const pending: PendingFeedback = {
      phase_id: "ask-1",
      prompt: "Explain the change",
      response_type: "text",
    };
    const resolveWorkflowFeedback = vi.fn().mockRejectedValue(
      new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"),
    );
    // Refreshed run has no pending_feedback, so AskUserDock unmounts.
    const getActiveWorkflowRun = vi
      .fn()
      .mockResolvedValue(workflowRun(4, undefined));

    const { composer, setWorkflow } = mountChat({
      resolveWorkflowFeedback,
      getActiveWorkflowRun,
    });
    setWorkflow(workflowRun(3, pending));

    typeDraft(composer(), "keep this draft visible");
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });

    // Dock unmounts after refresh, but draft and notice both remain visible.
    await waitFor(() => expect(screen.queryByTestId("ask-user-dock")).toBeNull());
    expect(composer().value).toBe("keep this draft visible");
    const notice = screen.getByTestId("composer-ask-notice");
    expect(notice.textContent).toMatch(/already answered/i);
    expect(notice.textContent).toMatch(/draft was kept/i);
  });

  it("agrees with projected decision options: refuses unlisted choice client-side and keeps draft and options visible", async () => {
    const pending: PendingFeedback = {
      phase_id: "decide-2",
      prompt: "Ship release?",
      response_type: "single_choice",
      options: ["ship", "hold"],
    };
    const resolveWorkflowFeedback = vi.fn();
    const resolveWorkflowDecision = vi.fn();
    const getActiveWorkflowRun = vi
      .fn()
      .mockResolvedValue(workflowRun(3, pending));

    const { composer, setWorkflow } = mountChat({
      resolveWorkflowFeedback,
      resolveWorkflowDecision,
      getActiveWorkflowRun,
    });
    setWorkflow(workflowRun(3, pending));

    typeDraft(composer(), "maybe");
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });

    await waitFor(() =>
      expect(screen.getByTestId("workflow-feedback-error").textContent).toContain("listed options"),
    );
    expect(resolveWorkflowDecision).not.toHaveBeenCalled();
    expect(resolveWorkflowFeedback).not.toHaveBeenCalled();
    expect(composer().value).toBe("maybe");
    expect(screen.getByLabelText("ship")).toBeTruthy();
    expect(screen.getByLabelText("hold")).toBeTruthy();
  });

  it("keeps options visible and reports the error when the host refuses a choice", async () => {
    const pending: PendingFeedback = {
      phase_id: "decide-2",
      prompt: "Ship release?",
      response_type: "single_choice",
      options: ["ship", "hold"],
      allow_other: true,
    };
    const resolveWorkflowFeedback = vi.fn();
    const resolveWorkflowDecision = vi.fn().mockRejectedValue(
      new LycaonApiError("unknown choice", 400, "decision_choice_invalid"),
    );
    const getActiveWorkflowRun = vi
      .fn()
      .mockResolvedValue(workflowRun(3, pending));

    const { composer, setWorkflow } = mountChat({
      resolveWorkflowFeedback,
      resolveWorkflowDecision,
      getActiveWorkflowRun,
    });
    setWorkflow(workflowRun(3, pending));

    typeDraft(composer(), "maybe");
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });

    await waitFor(() => expect(resolveWorkflowDecision).toHaveBeenCalledTimes(1));
    expect(resolveWorkflowFeedback).not.toHaveBeenCalled();
    expect(resolveWorkflowDecision).toHaveBeenCalledWith("run-1", "decide-2", {
      expected_revision: 3,
      choices: ["maybe"],
    });
    expect(composer().value).toBe("maybe");
    await waitFor(() =>
      expect(screen.getByTestId("workflow-feedback-error").textContent).toContain("unknown choice"),
    );
    expect(screen.getByLabelText("ship")).toBeTruthy();
    expect(screen.getByLabelText("hold")).toBeTruthy();
  });

  it.each(["the next question", "no question"])("places the notice of a late rejection correctly when %s is shown", async (next) => {
    const ask = (phase: string): PendingFeedback => ({
      phase_id: phase, prompt: `Question ${phase}`, response_type: "text",
    });
    const following = workflowRun(4, next === "no question" ? undefined : ask("ask-2"));
    let reject!: (err: unknown) => void;
    const resolveWorkflowFeedback = vi.fn(
      () => new Promise<never>((_resolve, rej) => { reject = rej; }),
    );
    const { composer, setWorkflow } = mountChat({
      resolveWorkflowFeedback,
      getActiveWorkflowRun: vi.fn().mockResolvedValue(following),
    });
    setWorkflow(workflowRun(3, ask("ask-1")));
    typeDraft(composer(), "my answer");
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    await waitFor(() => expect(resolveWorkflowFeedback).toHaveBeenCalledTimes(1));

    setWorkflow(following);
    reject(new LycaonApiError("feedback is not pending", 409, "feedback_not_pending"));
    await new Promise((resolve) => setTimeout(resolve, 0));
    flush();
    expect(composer().value).toBe("my answer");
    // It belongs to the closed question, so it never stands above the next one.
    expect(screen.queryByTestId("composer-ask-notice") !== null).toBe(next === "no question");
  });

  it("clears an accepted answer from the composer when the question closes before the host replies", async () => {
    let accept!: (value: unknown) => void;
    const resolveWorkflowFeedback = vi.fn(() => new Promise((resolve) => { accept = resolve; }));
    const { composer, setWorkflow } = mountChat({ resolveWorkflowFeedback });
    setWorkflow(workflowRun(3, { phase_id: "ask-1", prompt: "Explain", response_type: "text" }));
    typeDraft(composer(), "my answer");
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    await waitFor(() => expect(resolveWorkflowFeedback).toHaveBeenCalledTimes(1));

    setWorkflow(workflowRun(4));
    accept({});
    await waitFor(() => expect(composer().value).toBe(""));
  });
});
