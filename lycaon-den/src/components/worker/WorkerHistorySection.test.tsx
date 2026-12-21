import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import type { BoardView, WorkerHistoryResponse, WorkerTask } from "../../api/types.ts";
import {
  BRIEFING_DEBOUNCE_MS,
  resetBriefingLiveForTests,
  setBriefingClient,
  setBriefingClockForTests,
} from "../../briefing/briefing-live.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import {
  bindScrollportMotion,
  scrollportMotionContaining,
  unbindScrollportMotion,
} from "../../platform/scrolling/scrollport-motion.ts";
import { WorkerHistorySection, type WorkerHistoryFocusTarget } from "./WorkerHistorySection.tsx";

vi.mock("../../settings/editor/file-summary-settings.ts", () => ({
  fileSummariesEnabled: () => true,
  fileSummariesSettingKnown: () => true,
}));

const activeWorker: WorkerTask = {
  label: "reviewer-alpha",
  id: "job-2",
  worker_record_id: "rec-1",
  worker_name: "reviewer-alpha",
  round: 2,
  result_handle: "00000000-0000-4000-8000-0000000000b2",
  result_disposition: "unaccounted",
  parent_session_id: "sess-1",
  project_id: "proj-1",
  agent_type: "reviewer",
  status: "complete",
  created_at: "2026-11-15T01:05:00Z",
};

afterEach(() => {
  setLycaonClientForTest(null);
  resetBriefingLiveForTests();
});

describe("WorkerHistorySection", () => {
  it("loads bounded history on demand, pages earlier cursors, shows statuses, and exposes zero send controls", async () => {
    const getWorkerHistory = vi
      .fn()
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        before: 2,
        before_round: 2,
        messages: [
          {
            seq: 2,
            sender_role: "coordinator",
            round_ordinal: 2,
            body: "Re-verify token expiry edge cases.",
            read: true,
            read_state: "read",
            read_at: "2026-11-15T01:04:30Z",
            created_at: "2026-11-15T01:04:00Z",
          },
          {
            seq: 3,
            sender_role: "worker",
            round_ordinal: 2,
            body: "Should clock skew allow 30 seconds?",
            needs_reply: true,
            reply_state: "waiting",
            read: false,
            read_state: "unread",
            created_at: "2026-11-15T01:05:00Z",
          },
        ],
        rounds: [
          {
            ordinal: 2,
            worker_id: "job-2",
            status: "complete",
            result_handle: "00000000-0000-4000-8000-0000000000b2",
            result_disposition: "unaccounted",
            review_of: "00000000-0000-4000-8000-0000000000a2",
            result: { summary: "Verified round 2 diff." },
            created_at: "2026-11-15T01:05:00Z",
          },
        ],
      } satisfies WorkerHistoryResponse)
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        messages: [
          {
            seq: 1,
            sender_role: "coordinator",
            round_ordinal: 1,
            body: "Screened note before start.",
            read: false,
            read_state: "blocked",
            blocked_reason: "screened",
            created_at: "2026-11-15T01:00:00Z",
          },
        ],
        rounds: [
          {
            ordinal: 1,
            worker_id: "job-1",
            status: "complete",
            result_handle: "00000000-0000-4000-8000-0000000000b1",
            result_disposition: "shelved",
            shelve_reason: "superseded by round 2",
            review_of: "00000000-0000-4000-8000-0000000000a1",
            result: { summary: "Initial review pass." },
            created_at: "2026-11-15T01:01:00Z",
          },
        ],
      } satisfies WorkerHistoryResponse);

    setLycaonClientForTest({ getWorkerHistory } as never);
    const [focus, setFocus] = createSignal<WorkerHistoryFocusTarget | null>({ messageSeq: 3 });
    const onFocusHandled = vi.fn();

    const view = render(() => (
      <WorkerHistorySection
        worker={() => activeWorker}
        focusTarget={focus}
        onFocusHandled={onFocusHandled}
        onSelect={vi.fn()}
      />
    ));

    await waitFor(() =>
      expect(getWorkerHistory).toHaveBeenCalledWith(
        "proj-1",
        { sessionId: "sess-1", worker: "rec-1", limit: 20 },
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      ),
    );
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(2));
    await waitFor(() => expect(onFocusHandled).toHaveBeenCalled());
    setFocus(null);

    expect(view.container.querySelector("input, textarea, form")).toBeNull();
    expect(screen.getByText("Read")).toBeTruthy();
    expect(screen.getByText("Waiting for a reply")).toBeTruthy();
    expect(screen.getByText("Unread")).toBeTruthy();
    expect(screen.getByTestId("worker-round-disposition").textContent).toBe("Not accounted for");
    expect(screen.getByTestId("worker-round-reviewed-subject").textContent).toContain(
      "00000000-0000-4000-8000-0000000000a2",
    );

    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() =>
      expect(getWorkerHistory).toHaveBeenNthCalledWith(2, "proj-1", {
        sessionId: "sess-1",
        worker: "rec-1",
        before: 2,
        beforeRound: 2,
        limit: 20,
      }),
    );
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(3));
    const seqOrder = screen
      .getAllByTestId("worker-history-message")
      .map((el) => Number(el.getAttribute("data-message-seq")));
    expect(seqOrder).toEqual([1, 2, 3]);
    expect(screen.getByText("Could not be shown")).toBeTruthy();
    expect(screen.getByText("Shelved · superseded by round 2")).toBeTruthy();
    expect(screen.queryByTestId("worker-history-load-more")).toBeNull();
  });

  it("refetches and invalidates earlier loaded pages when message_history_revision changes", async () => {
    const getWorkerHistory = vi
      .fn()
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "working",
        before: 2,
        messages: [
          {
            seq: 2,
            sender_role: "coordinator",
            round_ordinal: 2,
            body: "Check retry jitter.",
            read: false,
            read_state: "unread",
            instruction_status: "queued",
            created_at: "2026-11-15T01:04:00Z",
          },
        ],
        rounds: [],
      } satisfies WorkerHistoryResponse)
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "working",
        messages: [
          {
            seq: 1,
            sender_role: "worker",
            round_ordinal: 1,
            body: "Earlier question.",
            needs_reply: true,
            reply_state: "waiting",
            read: true,
            read_state: "read",
            read_at: "2026-11-15T01:01:00Z",
            created_at: "2026-11-15T01:00:00Z",
          },
        ],
        rounds: [],
      } satisfies WorkerHistoryResponse)
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "working",
        before: 2,
        messages: [
          {
            seq: 2,
            sender_role: "coordinator",
            round_ordinal: 2,
            body: "Check retry jitter.",
            read: true,
            read_state: "read",
            read_at: "2026-11-15T01:05:00Z",
            created_at: "2026-11-15T01:04:00Z",
          },
        ],
        rounds: [],
      } satisfies WorkerHistoryResponse);

    setLycaonClientForTest({ getWorkerHistory } as never);
    const makeBoard = (revision: number): BoardView => ({
      summary: "",
      repo: { languages: [], file_count: 0, generated_at: "2026-11-15T01:00:00Z" },
      cost: null,
      pack_content_hash: "h",
      detail_level: "status",
      board: "",
      board_chars: 0,
      truncated: false,
      generated_at: "2026-11-15T01:00:00Z",
      now_line: "",
      workers: [
        {
          worker_id: "rec-1",
          name: "reviewer-alpha",
          agent_type: "reviewer",
          state: "working",
          round: 2,
          unread_message_count: 0,
          replies_waiting: 0,
          message_history_revision: revision,
        },
      ],
    });
    const [board, setBoard] = createSignal<BoardView | undefined>(makeBoard(1));

    render(() => (
      <WorkerHistorySection worker={() => activeWorker} board={board} onSelect={vi.fn()} />
    ));

    await waitFor(() => expect(screen.getByText("Unread")).toBeTruthy());

    // Load an earlier page, so both seq 1 and seq 2 are mounted.
    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(2));
    expect(screen.queryByTestId("worker-history-load-more")).toBeNull();

    // Advance only message_history_revision (unread_message_count, round, status unchanged).
    setBoard(makeBoard(2));
    await waitFor(() => expect(getWorkerHistory).toHaveBeenCalledTimes(3));
    await waitFor(() => expect(screen.getByText("Read")).toBeTruthy());
    // Earlier loaded page (seq 1) was invalidated and the Load earlier control returns.
    expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1);
    expect(screen.getByTestId("worker-history-load-more")).toBeTruthy();
  });

  it("loads an earlier round summary by result_handle only when expanded", async () => {
    let time = 0;
    const timers = new Map<number, { at: number; run: () => void }>();
    let nextId = 0;
    setBriefingClockForTests({
      now: () => time,
      setTimeout: (run, ms) => {
        const id = ++nextId;
        timers.set(id, { at: time + ms, run });
        return id;
      },
      clearTimeout: (h) => timers.delete(h as number),
    });

    const requestBriefing = vi.fn(async () => ({
      profile_id: "worker_result" as const,
      profile_version: "1",
      target_key: "00000000-0000-4000-8000-0000000000b1",
      scope_fingerprint: "fp",
      target: { result_handle: "00000000-0000-4000-8000-0000000000b1" },
      cache_epoch: "1",
      revision: "1",
      status: "idle" as const,
      pending_sections: [],
      outcome: { state: "succeeded" as const },
      section_failures: [], error_code: "",
      error_message: "",
      result: {
        summary: [
          {
            section_id: "summary",
            text: "Contribution: Checked round 1 auth invariants.",
            manifest_hash: "c".repeat(64),
            source: "summarizer" as const,
            reused: false,
            provider_id: "p",
            model: "m",
            evidence_quality: [],
            created_at: "2026-11-15T01:01:00Z",
          },
        ],
        evidence_ref: { project_id: "proj-1", record_id: "e".repeat(64) },
      },
    }));
    setBriefingClient(() => ({
      requestBriefing,
      getBriefingRecord: async () => {
        throw new Error("unused");
      },
    }));
    setLycaonClientForTest({
      getWorkerHistory: vi.fn().mockResolvedValue({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        messages: [],
        rounds: [
          {
            ordinal: 1,
            worker_id: "job-1",
            status: "complete",
            result_handle: "00000000-0000-4000-8000-0000000000b1",
            result_disposition: "landed",
            created_at: "2026-11-15T01:01:00Z",
          },
        ],
      } satisfies WorkerHistoryResponse),
    } as never);

    render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);
    const toggle = await screen.findByTestId("worker-round-summary-toggle-1");
    expect(requestBriefing).not.toHaveBeenCalled();

    flush(() => fireEvent.click(toggle));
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
        target_ref: { result_handle: "00000000-0000-4000-8000-0000000000b1" },
        trigger: "automatic",
      }),
    );
    expect(await screen.findByText(/Checked round 1 auth invariants\./)).toBeTruthy();
  });

  it("opens at a round by its job ID, just below the pinned titles", async () => {
    const round = (ordinal: number, jobId: string) => ({
      ordinal, worker_id: jobId, status: "complete" as const, created_at: "2026-11-15T01:01:00Z",
    });
    setLycaonClientForTest({
      getWorkerHistory: vi.fn().mockResolvedValue({
        worker_id: "rec-1", name: "reviewer-alpha", agent_type: "reviewer", state: "delivered", messages: [],
        // Rounds arrive out of order; the focus follows the job, not the position.
        rounds: [round(2, "job-2"), round(1, "job-1")],
      } satisfies WorkerHistoryResponse),
    } as never);
    const [focus, setFocus] = createSignal<WorkerHistoryFocusTarget | null>(null);
    const onFocusHandled = vi.fn();
    const pane = document.createElement("div");
    document.body.appendChild(pane);
    Object.defineProperty(pane, "scrollTop", { value: 0, writable: true });
    Object.defineProperty(pane, "scrollHeight", { value: 5000 });
    Object.defineProperty(pane, "clientHeight", { value: 400 });
    bindScrollportMotion(pane, pane, pane);
    onTestFinished(() => {
      unbindScrollportMotion(pane);
      pane.remove();
    });
    render(() => (
      <WorkerHistorySection worker={() => activeWorker} focusTarget={focus} onFocusHandled={onFocusHandled} onSelect={vi.fn()} />
    ), { container: pane });
    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(2));
    const summary = pane.querySelector<HTMLElement>(".den-worker-transcript-section-summary")!;
    summary.style.top = "62px";
    Object.defineProperty(summary, "offsetHeight", { value: 32 });
    const target = pane.querySelector<HTMLElement>('[data-round-job-id="job-1"]')!;
    const rect = (top: number) => ({ top, bottom: top + 40, left: 0, right: 0, width: 0, height: 40, x: 0, y: top, toJSON: () => ({}) });
    vi.spyOn(pane, "getBoundingClientRect").mockReturnValue(rect(0));
    vi.spyOn(target, "getBoundingClientRect").mockReturnValue(rect(700));
    const reveal = vi.spyOn(scrollportMotionContaining(pane)!, "revealOffset");

    setFocus({ roundJobId: "job-1" });
    await waitFor(() => expect(onFocusHandled).toHaveBeenCalled());
    expect(reveal).toHaveBeenCalledWith(700 - (62 + 32));
    expect(target.classList.contains("den-worker-history-item--highlight")).toBe(true);
  });
});
