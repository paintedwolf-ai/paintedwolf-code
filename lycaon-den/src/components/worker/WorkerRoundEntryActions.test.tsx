import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import type {
  CitationGrounding,
  WorkerHistoryResponse,
  WorkerHistoryRound,
  WorkerStatus,
  WorkerSummaryStatus,
  WorkerTask,
} from "../../api/types.ts";
import type { ResolveProjectRoot } from "../../api/project-path.ts";
import { allWorkerStatuses, allWorkerSummaryStatuses } from "../../api/enum-registries.ts";
import {
  BRIEFING_DEBOUNCE_MS,
  resetBriefingLiveForTests,
  setBriefingClient,
  setBriefingClockForTests,
} from "../../briefing/briefing-live.ts";
import { workerEvidenceSectionId } from "../../chat/worker/worker-evidence-model.ts";
import { ChatDestinationScope } from "../../chat/composer/chat-destination-scope.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "../../platform/navigation/open-source.ts";
import { WorkerTranscript } from "./WorkerTranscript.tsx";

vi.mock("../../settings/editor/file-summary-settings.ts", () => ({
  fileSummariesEnabled: () => true,
  fileSummariesSettingKnown: () => true,
}));

const copyMock = vi.fn().mockResolvedValue(true);
vi.mock("../../utils/clipboard.ts", () => ({
  copyToClipboard: (...args: unknown[]) => copyMock(...args),
}));

const addToChatSpy = vi.fn().mockResolvedValue({ status: "added" });
vi.mock("../../chat/composer/add-to-chat.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../chat/composer/add-to-chat.ts")>();
  return {
    ...actual,
    addToChat: (...args: unknown[]) => addToChatSpy(...args),
  };
});

const revealSpy = vi.fn();
vi.mock("../../shell/drawer-transcript-scroll.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../shell/drawer-transcript-scroll.ts")>();
  return {
    ...actual,
    revealDrawerTranscriptEntry: (entry: HTMLElement) => {
      revealSpy(entry);
      return actual.revealDrawerTranscriptEntry(entry);
    },
  };
});

/** Model-facing completion text the host keeps on a round; nothing in the drawer draws it. */
const ENVELOPE_SENTINEL = "envelope-sentinel-7f3a";

const audited = (handle: string): CitationGrounding => ({
  traced: true,
  cited_evidence: [{ handle, tool_call_id: `${handle}-call`, verdict: "traced" }],
});

function round(ordinal: number, fields: Partial<WorkerHistoryRound> = {}): WorkerHistoryRound {
  const jobId = `00000000-0000-4000-8000-00000000000${ordinal}`;
  return {
    ordinal,
    worker_id: jobId,
    status: "complete",
    worker_summary: {
      worker_id: jobId,
      child_session_id: "child-1",
      agent_type: "implementer",
      status: "complete",
      envelope: `<task><summary>${ENVELOPE_SENTINEL}</summary></task>`,
    },
    created_at: `2026-12-01T00:0${ordinal}:00Z`,
    ...fields,
  };
}

function history(rounds: WorkerHistoryRound[], agentType = "implementer"): WorkerHistoryResponse {
  return { worker_id: "rec-1", name: "audit", agent_type: agentType, state: "idle", brief: "Goal:\nAudit imports", rounds, messages: [] };
}

function liveWorker(job: WorkerHistoryRound, fields: Partial<WorkerTask> = {}): WorkerTask {
  return {
    id: job.worker_id,
    label: "audit",
    worker_record_id: "rec-1",
    worker_name: "audit",
    round: job.ordinal,
    project_id: "proj-1",
    parent_session_id: "sess-1",
    child_session_id: "child-1",
    agent_type: "implementer",
    status: "complete",
    brief: "Audit imports",
    created_at: job.created_at,
    ...fields,
  };
}

function renderDrawer(
  worker: WorkerTask,
  response: WorkerHistoryResponse,
  rootRefs: ResolveProjectRoot[] = [{ id: "root-1", path: "/repo", is_primary: true }],
) {
  setLycaonClientForTest({ getWorkerHistory: vi.fn().mockResolvedValue(response) } as never);
  return render(() => (
    <ChatDestinationScope destination={{ projectId: "proj-other", sessionId: "other-active-chat" }}>
      <WorkerTranscript
        workerId={worker.id}
        workers={[worker]}
        appStore={createAppStore()}
        projectDir="/repo"
        rootRefs={rootRefs}
      />
    </ChatDestinationScope>
  ));
}

const roundEntry = (jobId: string) =>
  document.querySelector<HTMLElement>(`[data-testid="worker-history-round"][data-round-job-id="${jobId}"]`)!;

describe("History round entry actions", () => {
  afterEach(() => {
    setLycaonClientForTest(null);
    resetBriefingLiveForTests();
    resetOpenSourceForTests();
    copyMock.mockClear();
    addToChatSpy.mockClear();
    revealSpy.mockClear();
  });

  it("copies each round's own job ID and reveals that round's Evidence entry, in any round order", async () => {
    const rounds = [1, 2, 3].map((ordinal) => {
      const plain = round(ordinal);
      return round(ordinal, { worker_summary: { ...plain.worker_summary!, grounding: audited(`r${ordinal}`) } });
    });
    const worker = liveWorker(rounds[2]!);
    for (const order of [rounds, [...rounds].reverse()]) {
      const view = renderDrawer(worker, history(order));
      await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(rounds.length));
      for (const target of order) {
        const entry = roundEntry(target.worker_id);
        fireEvent.click(within(entry).getByTestId("worker-detail-copy-job-id"));
        expect(copyMock).toHaveBeenLastCalledWith(target.worker_id);

        revealSpy.mockClear();
        fireEvent.click(within(entry).getByTestId("worker-detail-open-evidence"));
        await waitFor(() => {
          const evidence = document.getElementById(workerEvidenceSectionId(target.worker_id));
          expect(evidence).not.toBeNull();
          expect(revealSpy).toHaveBeenCalledWith(evidence);
        });
      }
      view.unmount();
    }
  });

  it("offers Open evidence only on a round the host audited", async () => {
    const plain = round(1);
    const checked = round(1, { worker_summary: { ...plain.worker_summary!, grounding: audited("r1") } });
    const unchecked = round(2);
    renderDrawer(liveWorker(unchecked), history([checked, unchecked]));
    await waitFor(() => expect(screen.getAllByTestId("worker-round-actions")).toHaveLength(2));
    expect(within(roundEntry(checked.worker_id)).queryByTestId("worker-detail-open-evidence")).not.toBeNull();
    expect(within(roundEntry(unchecked.worker_id)).queryByTestId("worker-detail-open-evidence")).toBeNull();
  });

  it("draws the actions inside each round entry of the History section's body", async () => {
    const rounds = [round(1), round(2)];
    renderDrawer(liveWorker(rounds[1]!), history(rounds));
    await waitFor(() => expect(screen.getAllByTestId("worker-round-actions")).toHaveLength(rounds.length));
    for (const group of screen.getAllByTestId("worker-round-actions")) {
      expect(group.closest('[data-section="history"] > .den-worker-transcript-section-body')).not.toBeNull();
      expect(group.closest("[data-round-job-id]")).not.toBeNull();
    }
  });

  it("offers a round's changed paths, with Open merged file only for a landed round", async () => {
    const openSink = vi.fn();
    registerOpenSourceSink(openSink);
    registerOpenSourceProjectLookup(() => ({ roots: [{ id: "root-1", path: "/repo", is_primary: true }] }));
    const landed = round(1, { result_disposition: "landed", result: { summary: "", change_report: { changed_paths: ["src/config.ts"] } } });
    const open = round(2, { result_disposition: "open", result: { summary: "", change_report: { changed_paths: ["src/other.ts"] } } });
    renderDrawer(liveWorker(open, { merge_status: "pending" }), history([landed, open]));
    await waitFor(() => expect(screen.getAllByTestId("worker-changed-path")).toHaveLength(2));

    expect(within(roundEntry(open.worker_id)).queryByTestId("worker-changed-path-open-merged")).toBeNull();

    const landedEntry = roundEntry(landed.worker_id);
    fireEvent.click(within(landedEntry).getByTestId("worker-changed-path-add-to-chat"));
    expect(addToChatSpy).toHaveBeenCalledTimes(1);
    expect(addToChatSpy).toHaveBeenCalledWith(
      { kind: "path-file", projectId: "proj-1", rootId: "root-1", path: "src/config.ts", name: "config.ts" },
      { destination: { projectId: "proj-1", sessionId: "sess-1" } },
    );
    expect(addToChatSpy).not.toHaveBeenCalledWith(
      expect.anything(),
      { destination: { projectId: "proj-other", sessionId: "other-active-chat" } },
    );
    fireEvent.click(within(landedEntry).getByTestId("worker-changed-path-open-merged"));
    await waitFor(() => {
      expect(openSink).toHaveBeenCalledWith(expect.objectContaining({ projectId: "proj-1", rootId: "root-1", path: "src/config.ts" }));
    });
  });

  it("opens a bare changed path in the chat's own folder and a labelled one in its folder", async () => {
    const changed = round(1, { result: { summary: "", change_report: { changed_paths: ["src/config.ts", "@web/src/config.ts"] } } });
    renderDrawer(liveWorker(changed, { workspace_root_id: "root-2" }), history([changed]), [
      { id: "root-1", path: "/web", label: "web", is_primary: true },
      { id: "root-2", path: "/api", label: "api", is_primary: false },
    ]);
    const buttons = await screen.findAllByTestId("worker-changed-path-add-to-chat");
    buttons.forEach((button) => fireEvent.click(button));
    expect(addToChatSpy.mock.calls.map(([file]) => file.rootId)).toEqual(["root-2", "root-1"]);
  });

  it("offers no file actions for a changed path of a folder that was removed", async () => {
    const changed = round(1, { result_disposition: "landed", result: { summary: "", change_report: { changed_paths: ["src/config.ts"] } } });
    renderDrawer(liveWorker(changed, { workspace_root_id: "root-removed" }), history([changed]));
    const path = await screen.findByTestId("worker-changed-path");
    expect(within(path).queryAllByRole("button")).toEqual([]);
  });

  it("offers the reviewed checkpoint per round with distinct live vs historical job IDs and settles in one mount", async () => {
    let time = 0;
    const timers = new Map<number, { at: number; run: () => void }>();
    let nextTimer = 1;
    setBriefingClockForTests({
      now: () => time,
      setTimeout: (run, delay) => {
        const id = nextTimer++;
        timers.set(id, { at: time + delay, run });
        return id as unknown as ReturnType<typeof setTimeout>;
      },
      clearTimeout: (id) => {
        timers.delete(id as unknown as number);
      },
    });
    const oldReviewed = "00000000-0000-4000-8000-0000000000a1";
    const liveReviewed = "00000000-0000-4000-8000-0000000000a3";
    const settledBriefing = {
      profile_id: "worker_result" as const,
      profile_version: "1",
      target_key: oldReviewed,
      scope_fingerprint: "fp",
      target: { result_handle: oldReviewed },
      cache_epoch: "1",
      revision: "1",
      status: "idle" as const,
      pending_sections: [],
      outcome: { state: "succeeded" as const },
      section_failures: [],
      error_code: "",
      error_message: "",
      result: {
        summary: [
          {
            section_id: "summary",
            text: "Contribution: Historical reviewed checkpoint summary.",
            manifest_hash: "c".repeat(64),
            source: "summarizer" as const,
            reused: false,
            provider_id: "p",
            model: "m",
            evidence_quality: [],
            created_at: "2026-12-01T00:05:00Z",
          },
        ],
        evidence_ref: { project_id: "proj-1", record_id: "e".repeat(64) },
      },
    };
    let resolveBriefing!: (value: typeof settledBriefing) => void;
    const requestBriefing = vi.fn(
      () =>
        new Promise<typeof settledBriefing>((resolve) => {
          resolveBriefing = resolve;
        }),
    );
    setBriefingClient(() => ({
      requestBriefing,
      getBriefingRecord: async () => {
        throw new Error("unused");
      },
    }));

    const historicalWithReview = round(1, { review_of: oldReviewed });
    const historicalWithoutReview = round(2);
    const liveJob = round(3, { review_of: liveReviewed });

    renderDrawer(
      liveWorker(liveJob, { agent_type: "reviewer", review_of: liveReviewed, workspace_kind: "reviewed_state" }),
      history([historicalWithReview, historicalWithoutReview, liveJob], "reviewer"),
    );

    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(3));
    // Historical round without its own review_of must not inherit the live job's review_of.
    expect(within(roundEntry(historicalWithoutReview.worker_id)).queryByTestId("worker-open-reviewed-checkpoint")).toBeNull();

    const oldEntry = roundEntry(historicalWithReview.worker_id);
    const toggle = within(oldEntry).getByTestId("worker-open-reviewed-checkpoint");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(toggle.textContent).toContain(oldReviewed);

    fireEvent.click(toggle);
    await waitFor(() => expect(toggle.getAttribute("aria-expanded")).toBe("true"));
    time += BRIEFING_DEBOUNCE_MS;
    for (const [id, timer] of [...timers]) {
      if (timer.at <= time) {
        timers.delete(id);
        timer.run();
      }
    }
    await waitFor(() =>
      expect(requestBriefing).toHaveBeenCalledWith("proj-1", {
        profile_id: "worker_result",
        target_ref: { result_handle: oldReviewed },
        trigger: "automatic",
      }),
    );
    // Pending before resolution, then settles to the reviewed checkpoint summary in the same mount.
    expect(within(oldEntry).queryByText(/Historical reviewed checkpoint summary\./)).toBeNull();
    resolveBriefing(settledBriefing);
    expect(await within(oldEntry).findByText(/Historical reviewed checkpoint summary\./)).toBeTruthy();
  });

  it("renders identical workspace actions from GET list and live SSE stream across all workspace kinds and scopes", async () => {
    const cases = [
      { name: "project read", kind: "project" as const, mode: "read" as const, wantProjectLine: true, wantShowInFiles: true },
      { name: "own_folder write", kind: "own_folder" as const, mode: "write" as const, wantProjectLine: false, wantShowInFiles: true },
      { name: "own_folder isolated read-only", kind: "own_folder" as const, mode: "read" as const, wantProjectLine: false, wantShowInFiles: false },
      { name: "reviewed_state", kind: "reviewed_state" as const, mode: "read" as const, wantProjectLine: false, wantShowInFiles: false },
      { name: "unreadable", kind: "unreadable" as const, mode: "read" as const, wantProjectLine: false, wantShowInFiles: false },
      { name: "undefined kind", kind: undefined, mode: "read" as const, wantProjectLine: false, wantShowInFiles: false },
    ];

    for (const tc of cases) {
      const job = round(1);

      // 1. From GET /workers list.
      const listWorker = liveWorker(job, {
        agent_type: tc.mode === "write" ? "implementer" : "explorer",
        scope: { mode: tc.mode },
        workspace_kind: tc.kind,
      });
      const listView = renderDrawer(listWorker, history([job], listWorker.agent_type));
      await waitFor(() => expect(within(roundEntry(job.worker_id)).getByTestId("worker-detail-copy-job-id")).toBeTruthy());
      expect(Boolean(within(roundEntry(job.worker_id)).queryByTestId("worker-detail-uses-project-files")), `list:${tc.name}`).toBe(tc.wantProjectLine);
      expect(Boolean(within(roundEntry(job.worker_id)).queryByTestId("worker-detail-show-in-files")), `list:${tc.name}`).toBe(tc.wantShowInFiles);
      listView.unmount();

      // 2. From live SSE updateWorker event.
      const app = createAppStore();
      app.actions.updateWorker({
        worker_id: job.worker_id,
        label: "Worker",
        project_id: "proj-1",
        parent_session_id: "sess-parent",
        child_session_id: listWorker.child_session_id,
        agent_type: listWorker.agent_type,
        status: "running",
        workspace_kind: tc.kind,
        scope: { mode: tc.mode },
      });
      // A subsequent event without workspace_kind or scope must not clear known values.
      app.actions.updateWorker({
        worker_id: job.worker_id,
        label: "Worker",
        project_id: "proj-1",
        parent_session_id: "sess-parent",
        child_session_id: listWorker.child_session_id,
        agent_type: listWorker.agent_type,
        status: "running",
      });
      const liveRow = app.state.workers.find((w) => w.id === job.worker_id)!;
      expect(liveRow.workspace_kind).toBe(tc.kind);
      expect(liveRow.scope?.mode).toBe(tc.mode);

      const liveView = renderDrawer(liveRow, history([job], liveRow.agent_type));
      await waitFor(() => expect(within(roundEntry(job.worker_id)).getByTestId("worker-detail-copy-job-id")).toBeTruthy());
      expect(Boolean(within(roundEntry(job.worker_id)).queryByTestId("worker-detail-uses-project-files")), `live:${tc.name}`).toBe(tc.wantProjectLine);
      expect(Boolean(within(roundEntry(job.worker_id)).queryByTestId("worker-detail-show-in-files")), `live:${tc.name}`).toBe(tc.wantShowInFiles);
      liveView.unmount();
    }
  });
});

describe("Worker drawer sections across worker states", () => {
  afterEach(() => setLycaonClientForTest(null));

  const reviewed = "00000000-0000-4000-8000-0000000000a1";
  const agents = [
    { agentType: "implementer", reviewOf: undefined },
    { agentType: "reviewer", reviewOf: reviewed },
  ] as const;
  // Every job status with a settled summary, and every summary status on a settled job.
  const states: { status: WorkerStatus; summaryStatus: WorkerSummaryStatus }[] = [
    ...allWorkerStatuses().map((status) => ({ status, summaryStatus: "complete" as const })),
    ...allWorkerSummaryStatuses().map((summaryStatus) => ({ status: "complete" as const, summaryStatus })),
  ];

  it("keeps the sections in order with no envelope text for every job status, round status and reviewer", async () => {
    for (const { status, summaryStatus } of states) {
      for (const { agentType, reviewOf } of agents) {
        // The drawer shows a later round; the first round's job row is not loaded.
        const base = round(2);
        const job = round(2, {
          status,
          review_of: reviewOf,
          worker_summary: { ...base.worker_summary!, agent_type: agentType, status: summaryStatus, review_of: reviewOf },
        });
        const worker = liveWorker(job, { status, agent_type: agentType, review_of: reviewOf });
        const view = renderDrawer(worker, history([round(1), job], agentType));
        await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(2));
        const label = `${agentType} ${status} ${summaryStatus}`;
        const pane = view.container.querySelector(".den-worker-transcript-pane")!;
        expect([...pane.children].map((child) => (child as HTMLElement).dataset.section), label).toEqual([
          "task",
          "history",
          "activity",
          "coordination",
          "evidence",
        ]);
        expect(view.container.textContent, label).not.toContain(ENVELOPE_SENTINEL);
        view.unmount();
      }
    }
  });
});
