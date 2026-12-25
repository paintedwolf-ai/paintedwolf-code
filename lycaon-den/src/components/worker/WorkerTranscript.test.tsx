import { disclosureToggle, isDisclosureOpen } from "../../test/transcript-disclosure-fixture.ts";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import type { WorkerTask } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { WorkerTranscript } from "./WorkerTranscript.tsx";
import { assertNamedControl } from "../../test/controls.ts";
import { startElapsableClock, stopElapsableClock } from "../../test/elapse.ts";

import { openFilesSurface } from "../../platform/navigation/open-files-surface.ts";
import { CHAT_ATTACHMENT_DRAG_TYPE } from "../../chat/composer/chat-attachment-drag.ts";
import { DEN_SCROLLPORT_VIEWPORT_CLASS } from "../../platform/scrolling/scrollport-frame-dom.ts";

vi.mock("../../platform/navigation/open-files-surface.ts", () => ({ openFilesSurface: vi.fn() }));

function runningWorker(id = "job-1"): WorkerTask {
  return {
    label: "implement",
    id,
    child_session_id: id.replace(/^job/, "child"),
    agent_type: "implement",
    status: "running",
    brief: "Fix the handler",
    created_at: "2026-01-01T00:00:00Z",
  };
}

function completeWorker(id = "job-1"): WorkerTask {
  return {
    label: "implement",
    id,
    child_session_id: id.replace(/^job/, "child"),
    agent_type: "implement",
    status: "complete",
    brief: "Fix the handler",
    created_at: "2026-01-01T00:00:00Z",
  };
}

/** The worker in a session whose history reports `charter` as the coordinator's brief. */
function withCharter(worker: WorkerTask, charter: string): WorkerTask {
  setLycaonClientForTest({
    getWorkerHistory: vi.fn().mockResolvedValue({
      worker_id: "rec-1", name: "implement", agent_type: worker.agent_type, state: "idle", brief: charter, rounds: [], messages: [],
    }),
  } as never);
  onTestFinished(() => setLycaonClientForTest(null));
  return { ...worker, worker_record_id: "rec-1", project_id: "proj-1", parent_session_id: "sess-1" };
}

function dragWorkerToolOutput(worker: WorkerTask): unknown {
  const appStore = createAppStore();
  appStore.actions.applyWorkerTranscriptRows(worker.child_session_id!, [{
    id: "worker-result-chat", ord: 2, role: "tool", origin: "tool",
    authority: "none", trust_tier: "untrusted", worker_id: worker.id,
    content: "worker output", created_at: "2026-01-01T00:00:01Z",
    tool_result: { content: "worker output", tool: "command", tool_call_id: "worker-command-chat",
      assistant_message_id: "worker-assistant-chat" },
  }]);
  const view = render(() => <WorkerTranscript workerId={worker.id} workers={[worker]}
    appStore={appStore} projectDir="/tmp/p" />);
  const activity = view.container.querySelector<HTMLElement>(".den-activity-span");
  if (activity && !isDisclosureOpen(activity)) flush(() => fireEvent.click(disclosureToggle(activity)));
  const card = view.container.querySelector<HTMLElement>('[data-tool-call-id="worker-command-chat"]')!;
  if (!isDisclosureOpen(card)) flush(() => fireEvent.click(disclosureToggle(card)));
  const data = new Map<string, string>();
  fireEvent.dragStart(within(card).getByTestId("action-links"),
    { dataTransfer: { setData: (type: string, value: string) => data.set(type, value), effectAllowed: "" } });
  return JSON.parse(data.get(CHAT_ATTACHMENT_DRAG_TYPE) ?? "null");
}

describe("WorkerTranscript", () => {
  it("drags worker tool output to chat, citing the worker session", () => {
    const ref = dragWorkerToolOutput({ ...completeWorker("job-chat"), project_id: "project-chat",
      child_session_id: "child-chat", parent_session_id: "parent-chat" });
    expect(ref).toMatchObject({ kind: "search-hit", projectId: "project-chat", sessionId: "child-chat", sourceRef: "worker-command-chat" });
  });

  it("opens worker tool output in Files with the child session identity", () => {
    const appStore = createAppStore();
    appStore.actions.applyWorkerTranscriptRows("child-output", [{
      id: "worker-result-output", ord: 2, role: "tool", origin: "tool",
      authority: "none", trust_tier: "untrusted", worker_id: "job-output",
      content: "worker output", created_at: "2026-01-01T00:00:01Z",
      tool_result: { content: "worker output", tool: "command", tool_call_id: "worker-command-output",
        assistant_message_id: "worker-assistant-output" },
    }]);
    const view = render(() => <WorkerTranscript workerId="job-output"
      workers={[{ ...completeWorker("job-output"), child_session_id: "child-output", project_id: "project-output" }]}
      appStore={appStore} projectDir="/tmp/p" />);
    const activity = view.container.querySelector<HTMLElement>(".den-activity-span");
    if (activity && !isDisclosureOpen(activity)) flush(() => fireEvent.click(disclosureToggle(activity)));
    const card = view.container.querySelector<HTMLElement>('[data-tool-call-id="worker-command-output"]')!;
    if (!isDisclosureOpen(card)) flush(() => fireEvent.click(disclosureToggle(card)));
    fireEvent.click(assertNamedControl(view.getByTestId("action-link-output"), "button"));
    expect(openFilesSurface).toHaveBeenCalledWith(expect.objectContaining({
      kind: "chat-content", projectId: "project-output", document: expect.objectContaining({
        sessionId: "child-output", messageId: "worker-result-output", toolCallId: "worker-command-output",
        content: { kind: "inline", text: "worker output", redaction: undefined },
      }),
    }));
    expect(card.querySelector("pre")).toBeNull();
  });

  it("shows authored HTML literally in the task brief", async () => {
    const worker = withCharter(runningWorker(), "Goal:\nUse snippet() with <mark> tags.");
    const { container } = render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[worker]}
        appStore={createAppStore()}
        projectDir="/tmp/p"
      />
    ));

    await waitFor(() => expect(container.textContent).toContain("Use snippet() with <mark> tags."));
    expect(container.querySelector("mark")).toBeNull();
  });

  it("shows a settled approval chicklet only in its owning worker", () => {
    const appStore = createAppStore();
    appStore.actions.applyWorkerTranscriptRows("child-1", [
      {
        id: "worker-assistant",
        ord: 1,
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        worker_id: "job-1",
        content: "",
        tool_calls: [{ id: "worker-command", name: "command", args: { command: "npm install" } }],
        created_at: "2026-01-01T00:00:00Z",
      },
      {
        id: "worker-result",
        ord: 2,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        worker_id: "job-1",
        content: "done",
        tool_result: {
          content: "done",
          tool: "command",
          tool_call_id: "worker-command",
          assistant_message_id: "worker-assistant",
          ui_visibility: "benign",
          checkpoint_decision: {
            checkpoint_id: "checkpoint-child",
            kind: "tool_approval",
            status: "approved",
            subject: "/Users/example/.npm",
            causing_command: "npm install",
          },
        },
        created_at: "2026-01-01T00:00:01Z",
      },
    ]);
    const [selected, setSelected] = createSignal("job-1");
    render(() => (
      <WorkerTranscript
        workerId={selected()}
        workers={[
          { ...runningWorker("job-1"), child_session_id: "child-1" },
          { ...runningWorker("job-2"), child_session_id: "child-2" },
        ]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getAllByTestId("checkpoint-decision-chicklet")).toHaveLength(1);
    expect(screen.getByTestId("checkpoint-decision-chicklet").getAttribute("data-status")).toBe("approved");
    expect(screen.getByTestId("checkpoint-decision-subject").textContent).toBe("/Users/example/.npm");
    flush(() => setSelected("job-2"));
    expect(screen.queryByTestId("checkpoint-decision-chicklet")).toBeNull();
    flush(() => setSelected("job-1"));
    expect(screen.getAllByTestId("checkpoint-decision-chicklet")).toHaveLength(1);
  });

  it("renders Activity section with transcript messages and evidence separately", () => {
    const appStore = createAppStore();
    appStore.actions.applyWorkerTranscriptRows("child-1", [
      {
        id: "a1",
        role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
        content: "**Done**",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[completeWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("worker-activity")).toBeTruthy();
    expect(within(screen.getByTestId("worker-activity")).getByRole("heading", { level: 3 })).toBeTruthy();
    expect(screen.getByTestId("message-stream")).toBeTruthy();
    expect(screen.queryByTestId("worker-working-indicator")).toBeNull();
  });

  it("shows a spinner at the bottom while the worker is still running", () => {
    const appStore = createAppStore();
    appStore.actions.applyWorkerTranscriptRows("child-1", [
      {
        id: "u1",
        role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const,
        kind: "worker_assignment", content: "Read main.go",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[runningWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("worker-working-indicator")).toBeTruthy();
    expect(screen.getByTestId("message-stream")).toBeTruthy();
    expect(screen.queryByTestId("thinking-indicator")).toBeNull();
  });

  it("shows only the spinner when running with no messages yet", () => {
    const appStore = createAppStore();

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[runningWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("worker-working-indicator")).toBeTruthy();
    expect(screen.queryByTestId("message-stream")).toBeNull();
    expect(screen.queryByTestId("worker-no-activity")).toBeNull();
  });

  it("shows pending child-session rows before coalesce flush", async () => {
    const appStore = createAppStore();
    const { queueWorkerTranscriptPatch } = await import(
      "../../chat/worker/worker-transcript-coalesce.ts"
    );
    queueWorkerTranscriptPatch(appStore, "child-1", {
      id: "u1",
      role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const,
      kind: "worker_assignment", content: "Say hi",
      created_at: "2026-01-01T00:00:00Z",
    });

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[runningWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("message-stream")).toBeTruthy();
    expect(screen.getByTestId("worker-working-indicator")).toBeTruthy();
  });

  it("shows tool-turn preview while cache is cold, including after the worker finishes", () => {
    const appStore = createAppStore();

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[
          {
            ...runningWorker(),
            tool_loops_used: 4,
          },
        ]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("worker-activity-preview").textContent).toBe(
      "4 turns so far",
    );
  });

  it("does not claim no activity when a finished worker has used tool turns", () => {
    const appStore = createAppStore();

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[
          {
            ...completeWorker(),
            tool_loops_used: 12,
          },
        ]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("worker-activity-preview").textContent).toBe(
      "12 turns so far",
    );
    expect(screen.queryByTestId("worker-no-activity")).toBeNull();
  });

  it("flags the Activity section as working while the worker runs", () => {
    const appStore = createAppStore();

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[runningWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    const activity = screen.getByTestId("worker-activity");
    expect(
      within(activity).getByTestId("worker-section-status").dataset.status,
    ).toBe("working");
  });

  it("settles the Task and Activity section cues when the worker is complete", async () => {
    const appStore = createAppStore();
    const worker = withCharter(completeWorker(), "Goal:\nFix the handler");

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[worker]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    const task = await screen.findByTestId("worker-dispatch");
    const activity = screen.getByTestId("worker-activity");
    expect(
      within(task).getByTestId("worker-section-status").dataset.status,
    ).toBe("complete");
    expect(
      within(activity).getByTestId("worker-section-status").dataset.status,
    ).toBe("complete");
  });

  it("shows empty activity copy when the worker finished without messages", () => {
    const appStore = createAppStore();

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[completeWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("worker-no-activity")).toBeTruthy();
    expect(screen.queryByTestId("worker-working-indicator")).toBeNull();
  });

  it("always shows coordination with an empty state when there are no notes or reservations", () => {
    const appStore = createAppStore();

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[completeWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    expect(screen.getByTestId("worker-coordination")).toBeTruthy();
  });

  it("renders coordination between activity and evidence with posted and received notes", () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "session-1", id: "session-1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "project-1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    appStore.actions.setFindings("session-1", appStore.state.sessionViewEpoch, {
      findings: [
        { agent: "job-1", summary: "My note", ref: "mine.go" },
        { agent: "job-2", summary: "Peer note", ref: "peer.go" },
      ],
      revision: 1,
    });
    appStore.actions.setBoard({
      summary: "ok",
      repo: { languages: [], file_count: 0, generated_at: "2026-01-01T00:00:00Z" },
      workers: [
        {
          name: "implementer",
          agent_type: "implement",
          state: "delivered",
          latest_job_id: "job-1",
          reservations: ["pkg/reserved.go"],
          result_handle: "result-1",
        },
      ],
      overlay_merge_plan: {
        pending_count: 2,
        entries: [
          { overlay_id: "result-1", worker: "implementer", conflict_paths: ["pkg/conflict.go"], promote_after: ["result-2"] },
          { overlay_id: "result-2", worker: "lexer" },
        ],
      },
      cost: null,
      pack_content_hash: "hash",
      detail_level: "compact",
      board: "",
      board_chars: 0,
      truncated: false,
      generated_at: "2026-01-01T00:00:00Z",
      now_line: "now",
    });

    render(() => (
      <WorkerTranscript
        workerId="job-1"
        workers={[completeWorker()]}
        appStore={appStore}
        projectDir="/tmp/p"
      />
    ));

    const coordination = screen.getByTestId("worker-coordination");
    expect(coordination).toBeTruthy();
    expect(screen.getByText("My note")).toBeTruthy();
    expect(screen.getByText("Peer note")).toBeTruthy();
    expect(screen.getByText("pkg/reserved.go")).toBeTruthy();
    expect(screen.getByTestId("worker-coordination-conflict").textContent).toBe("pkg/conflict.go");
    expect(screen.getByTestId("worker-coordination-lands-after").textContent).toBe("lexer");

    const pane = coordination.closest(".den-worker-transcript-pane");
    const sections = pane?.querySelectorAll("[data-section]");
    const keys = Array.from(sections ?? []).map((el) => el.getAttribute("data-section"));
    expect(keys.filter((key) => key !== "task")).toEqual([
      "activity", "coordination", "evidence",
    ]);
  });

  it.each([
    { merge: "judged", broken_paths: ["pkg/broken.go"] as string[], shows: "worker-coordination-broken" },
    { merge: "unknown", shows: "worker-coordination-merge-unknown" },
    { merge: "pending", shows: undefined },
  ] as const)("shows how a $merge result merges", ({ shows, ...outlook }) => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "session-1", id: "session-1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "project-1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    appStore.actions.setBoard({
      summary: "ok",
      repo: { languages: [], file_count: 0, generated_at: "2026-01-01T00:00:00Z" },
      workers: [{ name: "implementer", agent_type: "implement", state: "delivered", latest_job_id: "job-1", result_handle: "result-1" }],
      overlay_merge_plan: { pending_count: 1, entries: [{ overlay_id: "result-1", worker: "implementer", ...outlook }] },
      cost: null,
      pack_content_hash: "hash",
      detail_level: "compact",
      board: "",
      board_chars: 0,
      truncated: false,
      generated_at: "2026-01-01T00:00:00Z",
      now_line: "now",
    });
    render(() => <WorkerTranscript workerId="job-1" workers={[completeWorker()]} appStore={appStore} projectDir="/tmp/p" />);

    const shown = ["worker-coordination-conflict", "worker-coordination-broken", "worker-coordination-merge-unknown"]
      .filter((id) => screen.queryByTestId(id) !== null);
    expect(shown).toEqual(shows ? [shows] : []);
  });

  it("does not acknowledge an old evidence request after changing workers", async () => {
    startElapsableClock();
    onTestFinished(stopElapsableClock);
    const appStore = createAppStore();
    const workers = [completeWorker("job-1"), completeWorker("job-2")];
    const [selected, setSelected] = createSignal("job-1");
    const [focus, setFocus] = createSignal<"evidence" | undefined>("evidence");
    const handled = vi.fn();
    const view = render(() => <WorkerTranscript workerId={selected()} workers={workers}
      appStore={appStore} projectDir="/tmp/p" scrollToFocus={focus()} onScrollToFocusHandled={handled} />);
    onTestFinished(view.unmount);

    flush(() => {
      setSelected("job-2");
      setFocus(undefined);
    });
    await vi.advanceTimersByTimeAsync(200);
    expect(handled).not.toHaveBeenCalled();

    flush(() => setFocus("evidence"));
    await vi.advanceTimersByTimeAsync(200);
    expect(handled).toHaveBeenCalledOnce();
  });

  it("keeps scroll position when live worker and transcript rows update", async () => {
    const appStore = createAppStore();
    const [workers, setWorkers] = createSignal<WorkerTask[]>([runningWorker()]);
    appStore.actions.applyWorkerTranscriptRows("child-1", [
      {
        id: "a1",
        role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
        content: "First line",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);

    const { container } = render(() => (
      <WorkerTranscript workerId="job-1" workers={workers()} appStore={appStore} projectDir="/tmp/p" />
    ));

    const pane = () =>
      container.querySelector(".den-worker-transcript-pane") as HTMLDivElement | null;
    expect(pane()).toBeTruthy();
    Object.defineProperty(pane()!, "scrollHeight", { configurable: true, value: 2000 });
    Object.defineProperty(pane()!, "clientHeight", { configurable: true, value: 400 });
    await Promise.resolve();
    pane()!.scrollTop = 480;

    appStore.actions.applyWorkerTranscriptRows("child-1", [
      {
        id: "a1",
        role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
        content: "First line",
        created_at: "2026-01-01T00:00:00Z",
      },
      {
        id: "a2",
        role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
        content: "Second line",
        tool_calls: [{ id: "tc1", name: "read", args: { path: "main.go" } }],
        created_at: "2026-01-01T00:00:01Z",
      },
    ]);
    await Promise.resolve();
    expect(pane()?.scrollTop).toBe(480);

    setWorkers([
      {
        ...runningWorker(),
        tool_loops_used: 3,
      },
    ]);
    await Promise.resolve();
    expect(pane()?.scrollTop).toBe(480);
    expect(pane()?.isConnected).toBe(true);
  });

  it("attaches worker paging to the scrollport viewport even before scrollport motion binds", () => {
    const appStore = createAppStore();
    const { container } = render(() => (
      <div class={DEN_SCROLLPORT_VIEWPORT_CLASS} style={{ height: "400px" }}>
        <WorkerTranscript
          workerId="job-1"
          workers={[completeWorker()]}
          appStore={appStore}
          projectDir="/tmp/p"
        />
      </div>
    ));
    const pane = container.querySelector<HTMLDivElement>(".den-worker-transcript-pane");
    expect(pane).toBeTruthy();
    expect(pane?.style.getPropertyValue("--worker-reading-h")).toBeDefined();
  });
});
