import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import type { WorkerHistoryResponse, WorkerTask } from "../../api/types.ts";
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
import { createAppStore } from "../../store/app-state.ts";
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
            delivered: true,
            instruction_status: "applied",
            created_at: "2026-11-15T01:04:00Z",
          },
          {
            seq: 3,
            sender_role: "worker",
            round_ordinal: 2,
            body: "Should clock skew allow 30 seconds?",
            needs_reply: true,
            delivered: false,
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
            body: "Queued note before start.",
            delivered: false,
            instruction_status: "not_applied",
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
    expect(screen.getByText("Applied")).toBeTruthy();
    expect(screen.getByText("Needs reply")).toBeTruthy();
    expect(screen.getByText("Unread")).toBeTruthy();
    expect(screen.getByTestId("worker-round-disposition").textContent).toBe("Not accounted for");
    expect(screen.getByTestId("worker-round-reviewed-subject").textContent).toContain(
      "00000000-0000-4000-8000-0000000000a2",
    );

    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() =>
      expect(getWorkerHistory).toHaveBeenNthCalledWith(
        2,
        "proj-1",
        {
          sessionId: "sess-1",
          worker: "rec-1",
          before: 2,
          beforeRound: 2,
          limit: 20,
        },
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      ),
    );
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(3));
    const seqOrder = screen
      .getAllByTestId("worker-history-message")
      .map((el) => Number(el.getAttribute("data-message-seq")));
    expect(seqOrder).toEqual([1, 2, 3]);
    expect(screen.getByText("Not applied")).toBeTruthy();
    expect(screen.getByText("Shelved · superseded by round 2")).toBeTruthy();
    expect(screen.queryByTestId("worker-history-load-more")).toBeNull();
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

  it("loads worker history from event-first distinct worker_record_id before any reseed", async () => {
    const getWorkerHistory = vi.fn().mockResolvedValue({
      worker_id: "rec-event-distinct",
      name: "reviewer-event",
      agent_type: "reviewer",
      state: "delivered",
      messages: [
        {
          seq: 1,
          sender_role: "worker",
          round_ordinal: 1,
          body: "Event-first history payload.",
          delivered: true,
          created_at: "2026-12-28T12:00:00Z",
        },
      ],
      rounds: [
        {
          ordinal: 1,
          worker_id: "job-event-1",
          status: "complete",
          created_at: "2026-12-28T12:00:00Z",
        },
      ],
    } satisfies WorkerHistoryResponse);
    setLycaonClientForTest({ getWorkerHistory } as never);

    // Seed the store strictly via a live worker event (no setWorkers / mergeSessionWorkers reseed).
    const store = createAppStore();
    store.actions.updateWorker({
      worker_id: "job-event-1",
      worker_record_id: "rec-event-distinct",
      worker_name: "reviewer-event",
      label: "reviewer-event",
      parent_session_id: "sess-evt",
      agent_type: "reviewer",
      round: 1,
      status: "complete",
    });

    const eventSeeded = store.state.workers[0];
    expect(eventSeeded?.id).toBe("job-event-1");
    expect(eventSeeded?.worker_record_id).toBe("rec-event-distinct");

    render(() => (
      <WorkerHistorySection
        worker={() => ({ ...eventSeeded!, project_id: "proj-evt" })}
        onSelect={vi.fn()}
      />
    ));

    await waitFor(() =>
      expect(getWorkerHistory).toHaveBeenCalledWith(
        "proj-evt",
        { sessionId: "sess-evt", worker: "rec-event-distinct", limit: 20 },
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      ),
    );
    expect(await screen.findByText("Event-first history payload.")).toBeTruthy();
  });

  it("cancels and ignores an in-flight loadEarlier response after switching workers", async () => {
    const workerB: WorkerTask = {
      ...activeWorker,
      id: "job-b1",
      worker_record_id: "rec-2",
      worker_name: "reviewer-beta",
      label: "reviewer-beta",
      round: 1,
    };
    let resolveEarlierA!: (page: WorkerHistoryResponse) => void;
    let earlierASignal: AbortSignal | undefined;
    const getWorkerHistory = vi.fn(
      (_pid: string, params: { worker: string; before?: number }, opts?: { signal?: AbortSignal }) => {
        if (params.worker === "rec-1" && !params.before) {
          return Promise.resolve({
            worker_id: "rec-1",
            name: "reviewer-alpha",
            agent_type: "reviewer",
            state: "delivered",
            before: 2,
            before_round: 2,
            messages: [
              {
                seq: 2,
                sender_role: "worker",
                round_ordinal: 2,
                body: "Worker A round 2 message.",
                delivered: true,
                created_at: "2026-11-15T01:05:00Z",
              },
            ],
            rounds: [
              {
                ordinal: 2,
                worker_id: "job-a2",
                status: "complete",
                created_at: "2026-11-15T01:05:00Z",
              },
            ],
          } satisfies WorkerHistoryResponse);
        }
        if (params.worker === "rec-1" && params.before) {
          earlierASignal = opts?.signal;
          return new Promise<WorkerHistoryResponse>((resolve) => {
            resolveEarlierA = resolve;
          });
        }
        return Promise.resolve({
          worker_id: "rec-2",
          name: "reviewer-beta",
          agent_type: "reviewer",
          state: "delivered",
          messages: [
            {
              seq: 10,
              sender_role: "worker",
              round_ordinal: 1,
              body: "Worker B round 1 message.",
              delivered: true,
              created_at: "2026-11-15T01:06:00Z",
            },
          ],
          rounds: [
            {
              ordinal: 1,
              worker_id: "job-b1",
              status: "complete",
              created_at: "2026-11-15T01:06:00Z",
            },
          ],
        } satisfies WorkerHistoryResponse);
      },
    );
    setLycaonClientForTest({ getWorkerHistory } as never);

    const [worker, setWorker] = createSignal<WorkerTask>(activeWorker);
    const seenRounds: string[][] = [];
    render(() => (
      <WorkerHistorySection
        worker={worker}
        onSelect={vi.fn()}
        onRoundsChange={(rows) => seenRounds.push(rows.map((r) => r.worker_id))}
      />
    ));

    await screen.findByText("Worker A round 2 message.");
    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() => expect(resolveEarlierA).toBeDefined());

    // Switch to worker B while worker A's earlier page is still in flight.
    setWorker(workerB);
    await screen.findByText("Worker B round 1 message.");
    expect(earlierASignal?.aborted).toBe(true);

    // Late resolution from worker A must not appear under worker B.
    resolveEarlierA({
      worker_id: "rec-1",
      name: "reviewer-alpha",
      agent_type: "reviewer",
      state: "delivered",
      messages: [
        {
          seq: 1,
          sender_role: "worker",
          round_ordinal: 1,
          body: "Stale Worker A round 1 message.",
          delivered: true,
          created_at: "2026-11-15T01:00:00Z",
        },
      ],
      rounds: [
        {
          ordinal: 1,
          worker_id: "job-a1",
          status: "complete",
          created_at: "2026-11-15T01:00:00Z",
        },
      ],
    });
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(screen.queryByText("Stale Worker A round 1 message.")).toBeNull();
    expect(
      screen.getAllByTestId("worker-history-round").map((el) => el.getAttribute("data-round-job-id")),
    ).toEqual(["job-b1"]);
    expect(seenRounds.at(-1)).toEqual(["job-b1"]);
  });

  it("handles loadEarlier errors without unhandled rejection, keeps rows, and lets the user retry", async () => {
    const unhandled: unknown[] = [];
    const onUnhandled = (reason: unknown) => {
      unhandled.push(reason);
    };
    process.on("unhandledRejection", onUnhandled);
    onTestFinished(() => {
      process.off("unhandledRejection", onUnhandled);
    });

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
            sender_role: "worker",
            round_ordinal: 2,
            body: "Existing round 2 message.",
            delivered: true,
            created_at: "2026-11-15T01:05:00Z",
          },
        ],
        rounds: [
          {
            ordinal: 2,
            worker_id: "job-2",
            status: "complete",
            created_at: "2026-11-15T01:05:00Z",
          },
        ],
      } satisfies WorkerHistoryResponse)
      .mockRejectedValueOnce(new Error("history temporarily unavailable"))
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        messages: [
          {
            seq: 1,
            sender_role: "worker",
            round_ordinal: 1,
            body: "Recovered earlier round 1 message.",
            delivered: true,
            created_at: "2026-11-15T01:00:00Z",
          },
        ],
        rounds: [
          {
            ordinal: 1,
            worker_id: "job-1",
            status: "complete",
            created_at: "2026-11-15T01:00:00Z",
          },
        ],
      } satisfies WorkerHistoryResponse);
    setLycaonClientForTest({ getWorkerHistory } as never);

    render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);
    await screen.findByText("Existing round 2 message.");

    // First loadEarlier fails: keep existing rows, show error, offer retry, no unhandled rejection.
    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    const alert = await screen.findByTestId("worker-history-load-more-error");
    expect(alert.textContent).toContain("history temporarily unavailable");
    expect(screen.getByText("Existing round 2 message.")).toBeTruthy();
    const retryBtn = screen.getByTestId("worker-history-load-more");
    expect(retryBtn.textContent).toMatch(/try again/i);
    expect(unhandled).toHaveLength(0);

    // Clicking retry succeeds, clears the error, and merges earlier rows.
    fireEvent.click(retryBtn);
    await screen.findByText("Recovered earlier round 1 message.");
    expect(screen.queryByTestId("worker-history-load-more-error")).toBeNull();
    expect(screen.getAllByTestId("worker-history-message")).toHaveLength(2);
    expect(unhandled).toHaveLength(0);
  });
});
