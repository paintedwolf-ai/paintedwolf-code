import { FILMSTRIP_MIME } from "../../chat/visual/filmstrip-zip.ts";
import { createLycaonClient } from "../../api/client-impl.ts";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { pressComposerKey, sendDraft, typeDraft } from "../../test/composer-view-fixture.tsx";
import { ChatView } from "./ChatView.tsx";
import { transcriptViewportForSession } from "../../chat/stream/transcript-viewport.tsx";
import { ChatTabChromeProvider } from "../../chat/composer/chat-tab-chrome.tsx";
import { chatTabRailBindings, chatTabRailSessionId } from "../../chat/composer/chat-tab-rail-bindings.ts";
import { CHAT_ATTACHMENT_DRAG_TYPE } from "../../chat/composer/chat-attachment-drag.ts";
import { registerComposerAttachmentSink } from "../../chat/composer/add-to-chat.ts";
import { syncChatPrefsFromSnapshot } from "../../settings/chat/chat-prefs.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient, type ClientStubs } from "../../test/client-fixture.ts";
import { toolApprovalFixture } from "../../chat/checkpoint/approval-test-fixtures.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { resolvedNoticeActions, resetNoticeActionSinksForTest } from "../../notices/notice-actions.ts";
import { applyTurnOutcome, resetTurnOutcomesForTests } from "../../chat/recovery/turn-outcome.ts";
import { resetUnfinishedRewinds } from "../../test/unfinished-rewind-fixture.ts";
import { focusRegion } from "../../shortcuts/focus-region.ts";
import {
  pendingAttachmentsForSession,
} from "../../chat/composer/composer-attachment-store.ts";
import {
  removeComposerDocumentAttachment,
  stageComposerMutation,
} from "../../chat/composer/composer-document-store.ts";
import { composerDraftForSession } from "../../chat/composer/composer-drafts.ts";
import type { ResolveCheckpointRequest, Message, PendingFeedback, Session, WorkflowRun, WorkflowSummary } from "../../api/types.ts";

import { setComposerDraft } from "../../chat/composer/composer-drafts.ts";
import { clearPendingAttachments } from "../../chat/composer/composer-attachment-store.ts";

const runRewind = vi.hoisted(() =>
  vi.fn(async (_deps?: unknown, target?: { text?: string }) => {
    const restoredPrompt = target?.text ?? "";
    setComposerDraft(SESSION, restoredPrompt);
    clearPendingAttachments(SESSION);
    return {
      response: { restored_prompt: restoredPrompt },
      destination: { projectId: PROJECT, sessionId: SESSION },
      restoredPrompt,
      fallbackText: restoredPrompt,
      preRewindDraft: "",
      preRewindAttachmentIds: [],
      pending: [],
      rebuilt: true,
      droppedCount: 0,
      staging: { ok: true as const },
      transcriptRefreshed: true,
      draftRestored: true,
      attachmentsCleared: true,
      userEditedDuringRestore: false,
    };
  }),
);
vi.mock("../../chat/recovery/session-recovery.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../chat/recovery/session-recovery.ts")>()),
  runRewind,
}));
const alignRevealTarget = vi.hoisted(() => vi.fn());
vi.mock("../../chat/transcript/presentation/transcript-reveal.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../chat/transcript/presentation/transcript-reveal.ts")>()),
  alignRevealTarget,
}));

const SESSION = "sess-1";
const PROJECT = "proj-1";
const SESSION_SCOPE = { kind: "session", projectId: PROJECT, sessionId: SESSION } as const;

function message(id: string, role: "user" | "assistant", content: string, ord: number, runId?: string): Message {
  return {
    ...(runId ? { workflow_run_id: runId } : {}),
    id,
    role,
    origin: role === "user" ? "user" : "model",
    authority: role === "user" ? "user" : "none",
    trust_tier: "trusted",
    content,
    ord,
    seq: ord,
    created_at: "2026-01-01T00:00:00Z",
  };
}

const planWorkflow: WorkflowSummary = {
  id: "plan",
  version: "1.0.0",
  name: "Plan",
  icon: "route",
  featured: true,
  trigger: "/plan",
};

function workflowRun(pendingFeedback?: PendingFeedback): WorkflowRun {
  return {
    id: "run-1",
    session_id: SESSION,
    project_id: PROJECT,
    workflow_id: "plan",
    workflow_version: "1.0.0",
    revision: 3,
    status: "running",
    current_phase: "work",
    start_message_id: "ask-1",
    created_at: "t",
    updated_at: "t",
    ui: { current_phase_label: "Working", ...(pendingFeedback ? { pending_feedback: pendingFeedback } : {}) },
  };
}

function mountChat(options: { client?: ClientStubs; session?: Partial<Session>; servesSessionTabs?: boolean } = {}) {
  setLycaonClientForTest(stubClient(options.client ?? {}));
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
    ...options.session,
  });
  // Session data publishes before mounting its composer.
  flush();
  const onSend = vi.fn(async (_payload: import("./Composer.tsx").ComposerSendPayload) => true);
  const [surfaceActive, setSurfaceActive] = createSignal(true);
  const [destination, setDestination] = createSignal({session: SESSION, project: PROJECT});
  const mounted = render(() => (
    <ChatTabChromeProvider sessionKey={destination().session}>
      <ChatView
        appStore={appStore}
        recents={createRecentsStore()}
        projects={mockProjectsStore([wireProject("/tmp/p", PROJECT)])}
        projectId={destination().project}
        projectDir="/tmp/p"
        sessionId={destination().session}
        hasInitialPrompt={false}
        surfaceActive={surfaceActive()}
        servesSessionTabs={options.servesSessionTabs}
        onOpenWorker={() => {}}
        onOpenFiles={() => {}}
        onSend={onSend}
        onStop={() => {}}
      />
    </ChatTabChromeProvider>
  ));
  const composer = () => screen.getByTestId("chat-composer") as HTMLTextAreaElement;
  const setWorkflows = (input: { catalog?: WorkflowSummary[]; active?: WorkflowRun }) => {
    appStore.actions.setWorkflowState(SESSION, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: input.active,
      workflowRuns: input.active ? [input.active] : [],
      workflowCatalog: input.catalog ?? [],
      blueprints: [],
    });
    flush();
  };
  return { appStore, onSend, composer, setSurfaceActive, setWorkflows, setDestination, unmount: mounted.unmount };
}

function seedTranscript(appStore: ReturnType<typeof createAppStore>, options: { reply?: boolean; runId?: string } = {}) {
  const ask = message("ask-1", "user", "Summarize the release notes", 1, options.runId);
  const rows = options.reply === false ? [ask] : [ask, message("reply-1", "assistant", "Working on it", 2, options.runId)];
  appStore.actions.installTranscriptBaseline(SESSION, rows, rows.length);
  flush();
}

function dragData(types: string[], extra: Record<string, unknown> = {}) {
  return { dataTransfer: { types, ...extra } };
}

beforeEach(() => {
  syncChatPrefsFromSnapshot();
  runRewind.mockClear();
  alignRevealTarget.mockClear();
  resetTurnOutcomesForTests();
  resetUnfinishedRewinds();
  resetNoticeActionSinksForTest();
});

afterEach(() => {
  resetUnfinishedRewinds();
  setLycaonClientForTest(null);
});

describe("ChatView composer", () => {
  it("keeps Ask selection local and marks an armed workflow that requires Agent", () => {
    const updateSession = vi.fn();
    const { onSend, composer, setWorkflows } = mountChat({ session: { started: false }, client: { updateSession } });
    setWorkflows({ catalog: [{ ...planWorkflow, requires_agent: true }] });
    const group = screen.getByRole("radiogroup", { name: "Session mode" });
    const attach = screen.getByTestId("composer-attach");
    expect(composer().placeholder).toBe("What would you like to work on?");
    expect(group.parentElement).toBe(attach.parentElement);
    expect(group.compareDocumentPosition(attach) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    fireEvent.click(screen.getByTestId("session-launcher-tile-plan"));
    flush();
    fireEvent.click(screen.getByRole("radio", { name: "Ask" }));
    flush();
    expect(updateSession).not.toHaveBeenCalled();
    expect(screen.getByTestId("workflow-arm-chip").textContent).toContain("needs Agent");
    typeDraft(composer(), "Plan this change");
    const send = screen.getByTestId("composer-send");
    expect(send).toHaveProperty("disabled", true);
    fireEvent.click(send);
    flush();
    fireEvent.keyDown(composer(), { key: "Enter" });
    expect(onSend).not.toHaveBeenCalled();
    expect(composer().value).toBe("Plan this change");
    fireEvent.click(screen.getByTestId("workflow-arm-chip-clear"));
    flush();
    expect(composer().placeholder).toBe("Ask a question…");
  });

  it("fades the ambient intake hint to Ask and disables empty Send", async () => {
    vi.useFakeTimers();
    onTestFinished(() => { vi.useRealTimers(); });
    const { composer, setWorkflows } = mountChat({ session: { started: false } });
    setWorkflows({ active: {
      ...workflowRun(),
      workflow_id: "implement",
      attach_policy: "session_create",
      ui: {
        current_phase_label: "Looking around",
        request: { cadence: "each_turn", question: "What would you like to work on?" },
        request_state: { cadence: "each_turn", status: "waiting" },
      },
    } });
    const input = composer();
    input.blur();
    flush();
    const send = screen.getByTestId("composer-send");
    expect(send).toHaveProperty("disabled", false);

    fireEvent.click(screen.getByRole("radio", { name: "Ask" }));
    flush();
    expect(composer()).toBe(input);
    expect(input.placeholder).toBe("What would you like to work on?");
    expect(input.hasAttribute("data-hint-out")).toBe(true);
    expect(send).toHaveProperty("disabled", true);

    await vi.advanceTimersByTimeAsync(120);
    expect(input.placeholder).toBe("Ask a question…");
    expect(input.hasAttribute("data-hint-out")).toBe(false);
  });

  it("rests on Agent after confirmation before returning focus to the same composer", async () => {
    vi.useFakeTimers();
    onTestFinished(() => { vi.useRealTimers(); });
    const upgrade = vi.fn(async () => ({ id: SESSION, mode: "agent", started: true }));
    const { composer, appStore } = mountChat({ session: { mode: "ask" }, client: { updateSession: upgrade } });
    await vi.advanceTimersByTimeAsync(0);
    expect(document.activeElement).toBe(composer());
    const agent = screen.getByRole("radio", { name: "Agent" });
    agent.focus();
    fireEvent.click(agent);
    flush();
    expect(agent.getAttribute("aria-checked")).toBe("true");
    await vi.advanceTimersByTimeAsync(0);
    expect(upgrade).toHaveBeenCalledWith(SESSION, { mode: "agent" });
    expect(appStore.state.currentSession?.mode).toBe("agent");

    await vi.advanceTimersByTimeAsync(199);
    expect(screen.getByRole("radiogroup", { name: "Session mode" })).toBeTruthy();
    expect(document.activeElement).toBe(agent);
    await vi.advanceTimersByTimeAsync(1);
    expect(screen.queryByRole("radiogroup", { name: "Session mode" })).toBeNull();
    expect(document.activeElement).toBe(composer());

    appStore.actions.mergeSession({ id: SESSION, status: "idle", current_turn: 0 });
    expect(screen.queryByRole("radiogroup", { name: "Session mode" })).toBeNull();
  });

  it("sends a typed prompt to the session", async () => {
    const { onSend, composer } = mountChat();
    await sendDraft(composer(), "Explain the build");
    expect(onSend).toHaveBeenCalledWith(expect.objectContaining({ text: "Explain the build" }));
  });

  it("arms a workflow from its slash command and starts it on the next send", async () => {
    const { onSend, composer, setWorkflows } = mountChat();
    setWorkflows({ catalog: [planWorkflow] });
    // Enter would accept the slash suggestion; the send button submits the line as typed.
    typeDraft(composer(), "/plan");
    fireEvent.click(screen.getByTestId("composer-send"));
    flush();
    await waitFor(() => expect(screen.getByTestId("workflow-arm-chip").textContent).toContain("Plan"));
    expect(onSend).not.toHaveBeenCalled();

    await sendDraft(composer(), "Ship the release");
    expect(onSend).toHaveBeenCalledWith(expect.objectContaining({ text: "/plan Ship the release" }));
    expect(screen.queryByTestId("workflow-arm-chip")).toBeNull();
  });

  it("arms a workflow from the launcher and clears it from its chip", () => {
    const { setWorkflows } = mountChat();
    setWorkflows({ catalog: [planWorkflow] });
    fireEvent.click(screen.getByTestId("session-launcher-tile-plan"));
    flush();
    expect(screen.getByTestId("workflow-arm-chip")).toBeTruthy();
    fireEvent.click(screen.getByTestId("workflow-arm-chip-clear"));
    flush();
    expect(screen.queryByTestId("workflow-arm-chip")).toBeNull();
  });

  it("turns composer text into direction that rejects the pending tool approval", async () => {
    const resolveCheckpoint = vi.fn(async () => undefined);
    const { appStore, onSend, composer } = mountChat({ client: { resolveCheckpoint } });
    appStore.actions.setPendingCheckpoints(SESSION, appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, [{
      checkpointId: "cp-1",
      sessionId: SESSION,
      kind: "tool_approval",
      status: "pending",
      tool_approval: toolApprovalFixture({ tool: "request_tools", title: "Approve request_tools", command: "mkdir" }),
    }]);
    await sendDraft(composer(), "Use the scratch directory instead");
    expect(resolveCheckpoint).toHaveBeenCalledWith(SESSION, "cp-1", expect.objectContaining({
      action: "reject",
      guidance: "Use the scratch directory instead",
    }));
    expect(onSend).not.toHaveBeenCalled();
  });

  it("keeps typed composer text when rejecting the pending tool approval fails", async () => {
    const resolveCheckpoint = vi.fn(async () => {
      throw new Error("checkpoint resolve failed");
    });
    const { appStore, onSend, composer } = mountChat({ client: { resolveCheckpoint } });
    appStore.actions.setPendingCheckpoints(SESSION, appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, [{
      checkpointId: "cp-fail",
      sessionId: SESSION,
      kind: "tool_approval",
      status: "pending",
      tool_approval: toolApprovalFixture({ tool: "request_tools", title: "Approve request_tools", command: "mkdir" }),
    }]);
    typeDraft(composer(), "Keep this guidance on failure");
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    await waitFor(() =>
      expect(resolveCheckpoint).toHaveBeenCalledWith(SESSION, "cp-fail", expect.objectContaining({
        action: "reject",
        guidance: "Keep this guidance on failure",
      })),
    );
    await Promise.resolve();
    expect(onSend).not.toHaveBeenCalled();
    expect(composer().value).toBe("Keep this guidance on failure");
  });

  it("returns focus to the composer when the approval card it resolved leaves", async () => {
    if (!("inert" in HTMLElement.prototype)) {
      // Browsers reflect Solid's `inert` property to the attribute; jsdom does not.
      Object.defineProperty(HTMLElement.prototype, "inert", { configurable: true,
        get(this: HTMLElement) { return this.hasAttribute("inert"); },
        set(this: HTMLElement, value: boolean) { this.toggleAttribute("inert", value); } });
      onTestFinished(() => { delete (HTMLElement.prototype as unknown as Record<string, unknown>).inert; });
    }
    const resolveCheckpoint = vi.fn(async () => undefined);
    const { appStore, composer } = mountChat({ client: { resolveCheckpoint } });
    const setPending = (checkpoints: PendingCheckpoint[]) => appStore.actions.setPendingCheckpoints(
      SESSION, appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, checkpoints);
    setPending([{
      checkpointId: "cp-1", sessionId: SESSION, kind: "tool_approval", status: "pending", tool_approval: toolApprovalFixture({ tool: "request_tools", title: "Approve request_tools", command: "mkdir" }),
    }]);
    const no = await screen.findByTestId("approval-no");
    no.focus();
    fireEvent.click(no);
    flush();
    await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalled());
    setPending([]);
    await waitFor(() => expect(document.activeElement).toBe(composer()));
  });

  it.each(["approval", "question"] as const)("follows the chat after answering a pending %s unless the reader moved meanwhile", async (kind) => {
    const settle: Array<() => void> = [];
    const answer = vi.fn(() => new Promise<never>((resolve) => { settle.push(resolve as () => void); }));
    const { appStore, composer, setWorkflows } = mountChat({
      client: kind === "approval" ? { resolveCheckpoint: answer } : { resolveWorkflowFeedback: answer },
    });
    seedTranscript(appStore);
    const viewport = transcriptViewportForSession(SESSION)!;
    const ask = (round: number) => {
      if (kind === "question") {
        setWorkflows({ active: workflowRun({ phase_id: `ask-${round}`, prompt: "Which branch?", response_type: "text" }) });
        return screen.findByTestId("workflow-feedback-prompt");
      }
      appStore.actions.setPendingCheckpoints(SESSION, appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, [{
        checkpointId: `cp-${round}`, sessionId: SESSION, kind: "tool_approval", status: "pending",
        tool_approval: toolApprovalFixture({ tool: "request_tools", title: "Approve request_tools", command: "mkdir" }),
      }]);
      return screen.findByTestId("approval-no");
    };
    const send = async (text: string, round: number) => {
      typeDraft(composer(), text);
      pressComposerKey(composer(), { key: "Enter", code: "Enter" });
      await waitFor(() => expect(answer).toHaveBeenCalledTimes(round));
    };

    await ask(1);
    viewport.stopFollowing();
    flush();
    await send("first answer", 1);
    settle[0]!();
    await waitFor(() => expect(viewport.following()).toBe(true));
    await waitFor(() => expect(composer().value).toBe(""));

    await ask(2);
    await send("second answer", 2);
    // The reader leaves for an earlier place while the answer is on its way.
    viewport.stopFollowing();
    flush();
    settle[1]!();
    await waitFor(() => expect(composer().value).toBe(""));
    expect(viewport.following()).toBe(false);
  });

  it("answers a pending workflow question from the composer", async () => {
    const resolveWorkflowFeedback = vi.fn(async () => ({}));
    const { onSend, composer, setWorkflows } = mountChat({ client: { resolveWorkflowFeedback } });
    setWorkflows({ active: workflowRun({ phase_id: "ask-phase", prompt: "Which branch?", response_type: "text" }) });
    expect((await screen.findByTestId("workflow-feedback-prompt")).textContent).toContain("Which branch?");

    await sendDraft(composer(), "main");
    expect(resolveWorkflowFeedback).toHaveBeenCalledWith("run-1", "ask-phase", expect.anything());
    expect(onSend).not.toHaveBeenCalled();
  });

  it.each([
    { name: "sends an ordinary composer answer when the protected field is empty", filled: false },
    { name: "submits only the filled protected field and keeps the composer draft", filled: true },
  ])("$name", async ({ filled }) => {
    const resolveWorkflowFeedback = vi.fn(async () => ({}));
    const resolveWorkflowSecret = vi.fn(async () => ({}));
    const { composer, onSend, setWorkflows } = mountChat({ client: { resolveWorkflowFeedback, resolveWorkflowSecret } });
    setWorkflows({ active: workflowRun({
      phase_id: "ask-secure", prompt: "Provide access", response_type: "secret",
      secret: { name: "Access", scope: "chat" },
    }) });
    const field = await screen.findByLabelText("Access");
    const ordinary = "Use public data instead.";
    if (filled) fireEvent.input(field, { target: { value: crypto.randomUUID() } });
    typeDraft(composer(), ordinary);
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    if (filled) {
      await waitFor(() => expect(resolveWorkflowSecret.mock.calls.length).toBe(1));
      expect(resolveWorkflowFeedback.mock.calls.length).toBe(0);
      expect(composer().value).toBe(ordinary);
    } else {
      await waitFor(() => expect(resolveWorkflowFeedback).toHaveBeenCalledWith("run-1", "ask-secure", {
        expected_revision: 3, response: ordinary, secrets: undefined,
      }));
      expect(resolveWorkflowSecret.mock.calls.length).toBe(0);
      await waitFor(() => expect(composer().value).toBe(""));
    }
    expect(onSend).not.toHaveBeenCalled();
  });

  it("presents the session queue and sends it on request", async () => {
    const updateSessionQueue = vi.fn(async () => ({ queue_items: [], hold: false, sending: true, revision: 2 }));
    const { appStore } = mountChat({ client: { updateSessionQueue } });
    appStore.actions.setQueueDraft(SESSION, appStore.state.sessionViewEpoch, {
      queue_items: [{ id: "q-1", text: "Then run the tests", submitted_by: "00000000-0000-4000-8000-000000000002", created_at: "t" }],
      hold: false,
      sending: false,
      revision: 1,
    });
    flush();
    expect(screen.getByTestId("queue-popover-card").textContent).toContain("Then run the tests");
    fireEvent.click(screen.getByTestId("queue-send"));
    flush();
    await waitFor(() => expect(updateSessionQueue).toHaveBeenCalledWith(SESSION, expect.objectContaining({ op: "send" })));
  });
});

describe("ChatView transcript", () => {
  it("offers retry when an interrupted turn made no progress", async () => {
    const { appStore, onSend } = mountChat();
    seedTranscript(appStore, { reply: false });
    applyTurnOutcome({ id: SESSION, status: "idle", idle_disposition: "interrupted" });

    fireEvent.click(await screen.findByTestId("turn-interrupted-retry"));
    flush();
    await waitFor(() => expect(onSend).toHaveBeenCalledWith(expect.objectContaining({
      text: "Summarize the release notes",
      recovery: { action: "retry", after_message_id: "ask-1" },
    })));
  });

  it("offers to continue or rewind an interrupted turn that made progress", async () => {
    const previewSessionRewind = vi.fn(async () => ({ plan_digest: "digest-1", files: [], issues: [], truncated_message_count: 1 }));
    const { appStore, onSend } = mountChat({ client: { previewSessionRewind } });
    seedTranscript(appStore);
    applyTurnOutcome({ id: SESSION, status: "idle", idle_disposition: "interrupted" });

    fireEvent.click(await screen.findByTestId("turn-interrupted-keep-going"));
    flush();
    await waitFor(() => expect(onSend).toHaveBeenCalledWith(expect.objectContaining({
      text: "Keep going",
      recovery: { action: "continue", after_message_id: "reply-1" },
    })));
    fireEvent.click(screen.getByTestId("turn-interrupted-rewind-and-retry"));
    flush();
    await waitFor(() => expect(runRewind).toHaveBeenCalledWith(
      expect.objectContaining({ sessionId: SESSION }),
      expect.objectContaining({ action: "rewind", messageId: "ask-1" }),
      "digest-1",
    ));
    await waitFor(() => expect(onSend).toHaveBeenLastCalledWith(expect.objectContaining({ text: "Summarize the release notes" })));
  });

  it("offers a proposed workflow start until it is dismissed", () => {
    mountChat({ session: { ui: { pending_workflow_start: { workflow_id: "plan", workflow_version: "1.0.0", label: "Plan" } } } });
    expect(screen.getByTestId("workflow-start-proposal-card")).toBeTruthy();
    fireEvent.click(screen.getByTestId("workflow-start-proposal-dismiss"));
    flush();
    expect(screen.queryByTestId("workflow-start-proposal-card")).toBeNull();
  });

  it("aligns a workflow run's opening message when the rail jumps to it", async () => {
    const { appStore, setWorkflows } = mountChat();
    seedTranscript(appStore, { runId: "run-1" });
    setWorkflows({ active: workflowRun() });
    await waitFor(() => expect(document.querySelector("#msg-ask-1")).toBeTruthy());
    chatTabRailBindings()?.workflows.onJumpToRun(workflowRun());
    await waitFor(() => expect(alignRevealTarget).toHaveBeenCalledWith(document.querySelector("#msg-ask-1")));
  });

  it("hands focus entering the chat to the composer", async () => {
    const { composer } = mountChat();
    await waitFor(() => expect(focusRegion("chat")).toBe(true));
    expect(document.activeElement).toBe(composer());
  });
});

describe("ChatView recovery", () => {
  it("serves prompt notice actions for this chat", async () => {
    const { appStore, onSend } = mountChat();
    seedTranscript(appStore);
    const [retry] = resolvedNoticeActions({ actions: ["prompt_retry"], scope: SESSION_SCOPE });
    retry?.run?.();
    await waitFor(() => expect(onSend).toHaveBeenCalledWith(expect.objectContaining({
      text: "Summarize the release notes",
      recovery: { action: "retry", after_message_id: "reply-1" },
    })));
  });

  it("asks for confirmation when rewind and retry cannot rewind silently, then rewinds", async () => {
    const previewSessionRewind = vi.fn()
      .mockResolvedValueOnce({ plan_digest: "", files: [], issues: [{ root_id: "r", path: "a.txt", code: "modified_after" }], truncated_message_count: 1 })
      .mockResolvedValue({ plan_digest: "digest-1", files: [], issues: [], truncated_message_count: 1 });
    const { appStore } = mountChat({ client: { previewSessionRewind } });
    seedTranscript(appStore);
    const [rewind] = resolvedNoticeActions({ actions: ["prompt_rewind_and_retry"], scope: SESSION_SCOPE });
    rewind?.run?.();

    expect(await screen.findByTestId("session-recover-dialog")).toBeTruthy();
    const confirm = screen.getByTestId("session-recover-confirm") as HTMLButtonElement;
    await waitFor(() => expect(confirm.disabled).toBe(false));
    fireEvent.click(confirm);
    flush();
    await waitFor(() => expect(screen.queryByTestId("session-recover-dialog")).toBeNull());
    expect(runRewind).toHaveBeenCalledWith(
      expect.objectContaining({ sessionId: SESSION, projectId: PROJECT }),
      expect.objectContaining({ action: "rewind", messageId: "ask-1" }),
      "digest-1",
    );
  });

  it("keeps the dialog open with the host's reason when a rewind fails", async () => {
    const previewSessionRewind = vi.fn()
      .mockResolvedValueOnce({ plan_digest: "", files: [], issues: [{ root_id: "r", path: "a.txt", code: "modified_after" }], truncated_message_count: 1 })
      .mockResolvedValue({ plan_digest: "digest-1", files: [], issues: [], truncated_message_count: 1 });
    runRewind.mockRejectedValueOnce(new Error("The session moved on."));
    const { appStore } = mountChat({ client: { previewSessionRewind } });
    seedTranscript(appStore);
    resolvedNoticeActions({ actions: ["prompt_rewind_and_retry"], scope: SESSION_SCOPE })[0]?.run?.();

    const confirm = await screen.findByTestId("session-recover-confirm") as HTMLButtonElement;
    await waitFor(() => expect(confirm.disabled).toBe(false));
    fireEvent.click(confirm);
    flush();
    expect((await screen.findByTestId("session-recover-error")).textContent).toBe("The session moved on.");
    fireEvent.click(screen.getByTestId("session-recover-cancel"));
    flush();
    expect(screen.queryByTestId("session-recover-dialog")).toBeNull();
  });
});

describe("ChatView surface", () => {
  it("publishes rail bindings only while the surface is active", () => {
    const cancelWorker = vi.fn(async () => undefined);
    const { setSurfaceActive } = mountChat({ client: { cancelWorker } });
    const bindings = chatTabRailBindings();
    expect(bindings).not.toBeNull();
    bindings?.onCancelWorker("worker-1");
    expect(cancelWorker).toHaveBeenCalledWith("worker-1");
    expect(bindings?.cancellingWorkerId()).toBe("worker-1");
    setSurfaceActive(false);
    flush();
    expect(chatTabRailBindings()).toBeNull();
  });

  it("keeps serving its session's tab actions from a hidden surface the stage title bar relies on", () => {
    const cancelWorker = vi.fn(async () => undefined);
    const { setSurfaceActive } = mountChat({ client: { cancelWorker }, servesSessionTabs: true });
    setSurfaceActive(false);
    flush();
    expect(chatTabRailSessionId()).toBe(SESSION);
    chatTabRailBindings()?.onCancelWorker("worker-1");
    expect(cancelWorker).toHaveBeenCalledWith("worker-1");
  });

  it("attaches dropped files and in-app references to the composer", async () => {
    const uploadAttachment = vi.fn(async (_projectId: string, filename: string) => ({
      blob_id: "a".repeat(64), filename, mime: "text/plain", kind: "text", bytes: 5,
    }));
    mountChat({ client: { uploadAttachment } });
    // The shell registers the composer attachment sink for the visible chat.
    onTestFinished(registerComposerAttachmentSink({
      sessionId: () => SESSION,
      blockReason: () => null,
      projectId: () => PROJECT,
      projectRoots: () => [{ id: `${PROJECT}-root`, path: "/tmp/p" }],
      reveal: () => {},
    }));
    const chat = screen.getByTestId("chat-view");
    fireEvent.dragEnter(chat, dragData(["Files"]));
    flush();
    expect(screen.getByTestId("chat-drop-overlay").textContent).toContain("Drop to add to chat");
    fireEvent.drop(chat, dragData(["Files"], { files: [new File(["hello"], "notes.txt", { type: "text/plain" })] }));
    flush();
    expect(screen.queryByTestId("chat-drop-overlay")).toBeNull();
    await waitFor(() => expect(screen.getAllByTestId("composer-attachment-chip")).toHaveLength(1));

    const ref = { kind: "path-file", projectId: PROJECT, rootId: `${PROJECT}-root`, path: "src/main.ts", name: "main.ts" };
    const attachment = dragData([CHAT_ATTACHMENT_DRAG_TYPE], { getData: () => JSON.stringify(ref) });
    fireEvent.dragEnter(chat, attachment);
    flush();
    expect(screen.getByTestId("chat-drop-overlay")).toBeTruthy();
    fireEvent.drop(chat, attachment);
    flush();
    await waitFor(() => expect(screen.getAllByTestId("composer-attachment-chip")).toHaveLength(2));
    expect(uploadAttachment).toHaveBeenCalledTimes(1);
  });

  it("explains and refuses drops while the host is unreachable", () => {
    const uploadAttachment = vi.fn();
    const { appStore } = mountChat({ client: { uploadAttachment } });
    appStore.actions.setSidecarStatus("disconnected");
    flush();
    const chat = screen.getByTestId("chat-view");
    fireEvent.dragEnter(chat, dragData(["Files"]));
    flush();
    const reason = screen.getByTestId("chat-drop-overlay").textContent ?? "";
    expect(reason).not.toContain("Drop to add to chat");
    expect(reason.trim()).not.toBe("");
    fireEvent.drop(chat, dragData(["Files"], { files: [new File(["hello"], "notes.txt")] }));
    flush();
    expect(screen.queryByTestId("chat-drop-overlay")).toBeNull();
    expect(uploadAttachment).not.toHaveBeenCalled();
  });
});

it("remounting a deleted chat cannot rehydrate its session chrome", async () => {
 const client = createLycaonClient({baseUrl:"http://localhost:2345",apiToken:"synthetic"});
 const calls:string[]=[];
 vi.stubGlobal("fetch", vi.fn(async(url:string, init: RequestInit)=>{
   if(init.method==="DELETE")return new Response(null,{status:204});
   calls.push(new URL(url).pathname);
   return new Promise<Response>((_, reject)=>init.signal?.addEventListener("abort",()=>reject(init.signal?.reason instanceof Error ? init.signal.reason : new DOMException("Request aborted", "AbortError")),{once:true}));
 }));
 const reads = {
   getSessionProgress:client.getSessionProgress, getSessionFindings:client.getSessionFindings,
   getSessionQueue:client.getSessionQueue, getCoordinatorContext:client.getCoordinatorContext,
   listSessionBackgroundProcesses:client.listSessionBackgroundProcesses, listSessionPreviews:client.listSessionPreviews,
 };
 try {
   const first=mountChat({client:reads});
   await waitFor(()=>expect(calls.length).toBe(6));
   await client.deleteSession(SESSION);
   first.unmount();
   const stale=mountChat({client:reads});
   stale.setSurfaceActive(false);stale.setSurfaceActive(true);
   await Promise.resolve();
   expect(calls).toHaveLength(6);
 } finally {vi.unstubAllGlobals()}
});


it("keeps filmstrip and still requests with the owning chat during a delayed destination bootstrap", async () => {
  const getSessionArtifact = vi.fn((_session:string,_id:string) => new Promise<Blob>(() => {}));
  const { appStore, setDestination } = mountChat({ client: { getSessionArtifact } });
  const source = appStore.state.currentSession!;
  function rows(owner:string, ids:string[]):Message[] {
    return [message(owner+"-user","user","Show the captures",1),
      ...ids.map((id,index):Message=>({
        ...message(owner+"-tool"+index,"assistant","captured",index+2),role:"tool",origin:"tool",trust_tier:"untrusted",
        tool_result:{content:"captured",tool:"capture",visual:{id,mime:id.endsWith("strip") ? FILMSTRIP_MIME : "image/png",source:"capture"}},
      })),
      {...message(owner+"-reply","assistant","Here are the captures",ids.length+2),artifact_ids:ids},
    ];
  }
  appStore.actions.installTranscriptBaseline(SESSION,rows(SESSION,["old-strip","old-still"]),4);
  await waitFor(()=>expect(getSessionArtifact).toHaveBeenCalledWith(SESSION,"old-still"));
  setDestination({session:"next", project:"project-next"});
  await Promise.resolve();
  await Promise.resolve();
  const foreignBeforeLoad=getSessionArtifact.mock.calls.filter(call=>call[0]==="next"&&String(call[1]).startsWith("old-"));
  expect(foreignBeforeLoad).toEqual([]);
  appStore.actions.setCurrentSession({...source,id:"next",root_session_id:"next",project_id:"project-next"});
  appStore.actions.installTranscriptBaseline("next",rows("next",["new-still"]),3);
  await waitFor(()=>expect(getSessionArtifact).toHaveBeenCalledWith("next","new-still"));
  expect(getSessionArtifact).toHaveBeenCalledWith(SESSION,"old-strip");
  expect(getSessionArtifact.mock.calls.every(call=>call[0]===(String(call[1]).startsWith("old-")?SESSION:"next"))).toBe(true);
});

describe("attachment-free workflow answer and approval redirect preservation", () => {
  const stagedFile = {
    kind: "path-file" as const,
    id: "att-file-1",
    name: "notes.md",
    projectId: PROJECT,
    rootId: "root-1",
    path: "docs/notes.md",
  };
  const stagedPastedText = {
    kind: "text" as const,
    id: "att-paste-1",
    name: "pasted-1.txt",
    blobId: "b".repeat(64),
    mime: "text/plain",
    byteLength: 120_000,
    pastedLargeText: true,
  };

  const destination = { projectId: PROJECT, sessionId: SESSION };
  const clearStaged = async () => {
    for (const att of [...pendingAttachmentsForSession(SESSION)]) {
      await removeComposerDocumentAttachment(destination, att.id);
    }
    flush();
  };

  it("sends tool_approval redirect guidance while keeping staged files and pasted text intact for the next prompt", async () => {
    const resolveCheckpoint = vi.fn(async () => undefined);
    const { appStore, onSend, composer, unmount } = mountChat({
      client: { resolveCheckpoint },
    });
    const setPending = (checkpoints: PendingCheckpoint[]) =>
      appStore.actions.setPendingCheckpoints(
        SESSION,
        appStore.state.sessionViewEpoch,
        appStore.state.checkpointEventEpoch,
        checkpoints,
      );

    const toolCp: PendingCheckpoint = {
      checkpointId: "cp-tool-1",
      sessionId: SESSION,
      kind: "tool_approval",
      status: "pending",
      tool_approval: toolApprovalFixture({ tool: "request_tools", title: "Approve request_tools", command: "mkdir" }),
    };
    setPending([toolCp]);
    expect((await stageComposerMutation(destination, [stagedFile, stagedPastedText])).ok).toBe(true);
    flush();

    await sendDraft(composer(), "use a different command");
    await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledTimes(1));
    expect(resolveCheckpoint).toHaveBeenCalledWith(SESSION, toolCp.checkpointId, {
      kind: "tool_approval",
      action: "reject",
      guidance: "use a different command",
    } satisfies ResolveCheckpointRequest);
    expect(onSend).not.toHaveBeenCalled();
    await waitFor(() => expect(composerDraftForSession(SESSION)).toBe(""));
    expect(pendingAttachmentsForSession(SESSION).map((a) => a.id)).toEqual([
      "att-file-1",
      "att-paste-1",
    ]);

    setPending([]);
    await sendDraft(composer(), "normal prompt with attachments");
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(1));
    expect(onSend.mock.calls[0]?.[0]?.references?.length).toBe(1);
    expect(onSend.mock.calls[0]?.[0]?.attachments?.length).toBe(1);

    unmount();
  });

  it("sends content_apply redirect guidance while keeping staged pasted text intact for the next prompt", async () => {
    const resolveCheckpoint = vi.fn(async () => undefined);
    const { appStore, onSend, composer, unmount } = mountChat({
      client: { resolveCheckpoint },
    });
    const setPending = (checkpoints: PendingCheckpoint[]) =>
      appStore.actions.setPendingCheckpoints(
        SESSION,
        appStore.state.sessionViewEpoch,
        appStore.state.checkpointEventEpoch,
        checkpoints,
      );

    const contentCp: PendingCheckpoint = {
      checkpointId: "cp-content-1",
      sessionId: SESSION,
      kind: "content_apply",
      status: "pending",
      content_apply: {
        tool: "edit_file",
        path: "src/app.ts",
        after: "updated",
        hunks: [],
      },
    };
    setPending([contentCp]);
    expect((await stageComposerMutation(destination, [stagedPastedText])).ok).toBe(true);
    flush();

    await sendDraft(composer(), "revise the diff");
    await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledTimes(1));
    expect(resolveCheckpoint).toHaveBeenCalledWith(SESSION, contentCp.checkpointId, {
      kind: "content_apply",
      decision: "reject",
      guidance: "revise the diff",
    } satisfies ResolveCheckpointRequest);
    expect(onSend).not.toHaveBeenCalled();
    await waitFor(() => expect(composerDraftForSession(SESSION)).toBe(""));
    expect(pendingAttachmentsForSession(SESSION).map((a) => a.id)).toEqual(["att-paste-1"]);

    setPending([]);
    await sendDraft(composer(), "normal prompt with pasted text");
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(1));
    expect(onSend.mock.calls[0]?.[0]?.attachments?.length).toBe(1);

    unmount();
  });

  it("blocks pending workflow ask sends with staged files before API calls and allows send after removal", async () => {
    const resolveWorkflowFeedback = vi.fn().mockResolvedValue({});
    const { onSend, composer, setWorkflows, unmount } = mountChat({
      client: { resolveWorkflowFeedback },
    });
    const attemptBlockedSend = async (text: string) => {
      typeDraft(composer(), text);
      pressComposerKey(composer(), { key: "Enter", code: "Enter" });
      await Promise.resolve();
      flush();
    };

    setWorkflows({
      active: workflowRun({
        phase_id: "ask-scope",
        prompt: "Clarify scope",
        response_type: "text",
      }),
    });
    await waitFor(() => expect(screen.getByTestId("ask-user-dock")).toBeTruthy());
    expect((await stageComposerMutation(destination, [stagedFile])).ok).toBe(true);
    flush();
    await attemptBlockedSend("focus on parser");

    expect(resolveWorkflowFeedback).not.toHaveBeenCalled();
    expect(composerDraftForSession(SESSION)).toBe("focus on parser");
    expect(pendingAttachmentsForSession(SESSION).map((a) => a.id)).toEqual(["att-file-1"]);

    await clearStaged();
    await sendDraft(composer(), "focus on parser");
    await waitFor(() => expect(resolveWorkflowFeedback).toHaveBeenCalledTimes(1));
    setWorkflows({});

    expect((await stageComposerMutation(destination, [stagedFile, stagedPastedText])).ok).toBe(true);
    flush();
    await sendDraft(composer(), "normal prompt with attachments");
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(1));
    expect(onSend.mock.calls[0]?.[0]?.references?.length).toBe(1);
    expect(onSend.mock.calls[0]?.[0]?.attachments?.length).toBe(1);

    unmount();
  });

  it("answers the active run instead of an earlier run with the same phase before and after the new message arrives", async () => {
    const resolveWorkflowDecision = vi.fn().mockResolvedValue({});
    const { appStore, composer, unmount } = mountChat({
      client: { resolveWorkflowDecision },
    });

    const oldRun: WorkflowRun = {
      ...workflowRun({
        phase_id: "intake",
        prompt: "Old run question",
        response_type: "single_choice",
        options: ["old-a", "old-b"],
      }),
      id: "run-1",
      revision: 2,
      status: "failed",
    };
    const newRun: WorkflowRun = {
      ...workflowRun({
        phase_id: "intake",
        prompt: "New run question",
        response_type: "single_choice",
        options: ["new-x", "new-y"],
      }),
      id: "run-2",
      revision: 5,
      status: "running",
    };

    // Earlier run left an unanswered workflow_feedback message for the same phase, plus a message without a run id.
    appStore.actions.upsertMessage({
      id: "msg-run-1",
      role: "system",
      origin: "host",
      authority: "system",
      trust_tier: "trusted",
      kind: "workflow_feedback",
      content: "Old run question",
      workflow_run_id: "run-1",
      workflow_feedback: {
        phase_id: "intake",
        prompt: "Old run question",
        response_type: "single_choice",
        options: ["old-a", "old-b"],
      },
      created_at: "2026-01-01T00:00:00Z",
    });
    appStore.actions.upsertMessage({
      id: "msg-no-run",
      role: "system",
      origin: "host",
      authority: "system",
      trust_tier: "trusted",
      kind: "workflow_feedback",
      content: "Orphan question",
      workflow_feedback: {
        phase_id: "intake",
        prompt: "Orphan question",
        response_type: "single_choice",
        options: ["orphan-a", "orphan-b"],
      },
      created_at: "2026-01-01T00:00:30Z",
    });

    // 1. Before run-2's transcript message arrives: dock shows run-2's options and submits to run-2.
    appStore.actions.setWorkflowState(SESSION, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: newRun,
      workflowRuns: [oldRun, newRun],
      workflowCatalog: [],
      blueprints: [],
    });
    flush();
    await waitFor(() => expect(screen.getByTestId("ask-user-dock")).toBeTruthy());
    expect(screen.queryByLabelText("old-a")).toBeNull();
    expect(screen.queryByLabelText("orphan-a")).toBeNull();
    fireEvent.click(screen.getByLabelText("new-x"));
    flush();
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    await waitFor(() => expect(resolveWorkflowDecision).toHaveBeenCalledTimes(1));
    expect(resolveWorkflowDecision).toHaveBeenLastCalledWith("run-2", "intake", {
      expected_revision: 5,
      choices: ["new-x"],
      secrets: undefined,
    });

    // 2. Switching to a new run in the same phase without response_type drops the old dock
    // and blocks submit until the new run's message arrives.
    const thirdRunNoType: WorkflowRun = {
      ...workflowRun({
        phase_id: "intake",
        prompt: "Third run question",
      }),
      id: "run-3",
      revision: 9,
      status: "running",
    };
    appStore.actions.setWorkflowState(SESSION, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: thirdRunNoType,
      workflowRuns: [oldRun, newRun, thirdRunNoType],
      workflowCatalog: [],
      blueprints: [],
    });
    flush();

    expect(screen.queryByTestId("ask-user-dock")).toBeNull();
    expect(screen.queryByLabelText("new-x")).toBeNull();
    expect(screen.queryByLabelText("old-a")).toBeNull();
    expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(true);
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    await Promise.resolve();
    flush();
    expect(resolveWorkflowDecision).toHaveBeenCalledTimes(1);

    // 3. Once run-3's transcript message arrives, its choices appear and submitting answers run-3.
    appStore.actions.upsertMessage({
      id: "msg-run-3",
      role: "system",
      origin: "host",
      authority: "system",
      trust_tier: "trusted",
      kind: "workflow_feedback",
      content: "Third run card question",
      workflow_run_id: "run-3",
      workflow_feedback: {
        phase_id: "intake",
        prompt: "Third run card question",
        response_type: "single_choice",
        options: ["card-x", "card-y"],
      },
      created_at: "2026-01-01T00:01:00Z",
    });
    flush();
    await waitFor(() => expect(screen.getByLabelText("card-y")).toBeTruthy());
    fireEvent.click(screen.getByLabelText("card-y"));
    flush();
    await waitFor(() =>
      expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false),
    );
    pressComposerKey(composer(), { key: "Enter", code: "Enter" });
    await waitFor(() => expect(resolveWorkflowDecision).toHaveBeenCalledTimes(2));
    expect(resolveWorkflowDecision).toHaveBeenLastCalledWith("run-3", "intake", {
      expected_revision: 9,
      choices: ["card-y"],
      secrets: undefined,
    });

    unmount();
  });
});
