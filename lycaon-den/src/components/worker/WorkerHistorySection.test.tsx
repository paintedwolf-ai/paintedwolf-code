import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { Show, createSignal, flush } from "solid-js";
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

  it("recovers from earlier-page rejection without unhandled rejections and retries with the same cursors", async () => {
    const unhandled: unknown[] = [];
    const onUnhandled = (reason: unknown) => unhandled.push(reason);
    process.on("unhandledRejection", onUnhandled);
    onTestFinished(() => {
      process.off("unhandledRejection", onUnhandled);
    });

    let rejectFirstEarlier!: (reason?: unknown) => void;
    const getWorkerHistory = vi
      .fn()
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        before: 12,
        before_round: 2,
        messages: [
          {
            seq: 12,
            sender_role: "coordinator",
            round_ordinal: 2,
            body: "Round 2 instruction.",
            delivered: true,
            created_at: "2026-11-15T01:04:00Z",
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
      .mockImplementationOnce(
        () =>
          new Promise<WorkerHistoryResponse>((_resolve, reject) => {
            rejectFirstEarlier = reject;
          }),
      )
      .mockResolvedValueOnce({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        messages: [
          {
            seq: 11,
            sender_role: "coordinator",
            round_ordinal: 1,
            body: "Round 1 instruction.",
            delivered: true,
            created_at: "2026-11-15T01:00:00Z",
          },
        ],
        rounds: [
          {
            ordinal: 1,
            worker_id: "job-1",
            status: "complete",
            created_at: "2026-11-15T01:01:00Z",
          },
        ],
      } satisfies WorkerHistoryResponse);

    setLycaonClientForTest({ getWorkerHistory } as never);
    render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);

    const btn = (await screen.findByRole("button", { name: /load earlier/i })) as HTMLButtonElement;
    expect(screen.getByText("Round 2 instruction.")).toBeTruthy();

    flush(() => fireEvent.click(btn));
    expect(btn.disabled).toBe(true);
    expect(getWorkerHistory).toHaveBeenNthCalledWith(
      2,
      "proj-1",
      expect.objectContaining({ before: 12, beforeRound: 2 }),
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );

    rejectFirstEarlier(new Error("earlier-page-failed"));
    await waitFor(() => expect(btn.disabled).toBe(false));
    await Promise.resolve();
    expect(unhandled).toEqual([]);
    // Existing rows remain visible and cursors are preserved for retry.
    expect(screen.getByText("Round 2 instruction.")).toBeTruthy();

    flush(() => fireEvent.click(btn));
    expect(await screen.findByText("Round 1 instruction.")).toBeTruthy();
    expect(getWorkerHistory).toHaveBeenNthCalledWith(
      3,
      "proj-1",
      expect.objectContaining({ before: 12, beforeRound: 2 }),
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
  });

  it("ignores a late earlier-page response from worker A after keyed switch to worker B even if transport ignores abort", async () => {
    const workerB: WorkerTask = {
      ...activeWorker,
      id: "job-b2",
      worker_record_id: "rec-b",
      worker_name: "reviewer-beta",
      label: "reviewer-beta",
    };

    let resolveLateA!: (value: WorkerHistoryResponse) => void;
    let signalA: AbortSignal | undefined;
    const getWorkerHistory = vi.fn(
      (_pid: string, opts: { worker?: string; before?: number }, reqOpts?: { signal?: AbortSignal }) => {
        if (opts.worker === "rec-a" || opts.worker === "rec-1") {
          if (opts.before === 10) {
            signalA = reqOpts?.signal;
            // Transport intentionally ignores reqOpts.signal and resolves late after switch.
            return new Promise<WorkerHistoryResponse>((resolve) => {
              resolveLateA = resolve;
            });
          }
          return Promise.resolve({
            worker_id: "rec-1",
            name: "reviewer-alpha",
            agent_type: "reviewer",
            state: "delivered",
            before: 10,
            before_round: 2,
            messages: [],
            rounds: [{ ordinal: 2, worker_id: "job-2", status: "complete", created_at: "2026-11-15T01:05:00Z" }],
          } satisfies WorkerHistoryResponse);
        }
        return Promise.resolve({
          worker_id: "rec-b",
          name: "reviewer-beta",
          agent_type: "reviewer",
          state: "delivered",
          before: 4,
          before_round: 1,
          messages: [],
          rounds: [{ ordinal: 2, worker_id: "job-b2", status: "complete", created_at: "2026-11-15T01:06:00Z" }],
        } satisfies WorkerHistoryResponse);
      },
    );

    setLycaonClientForTest({ getWorkerHistory } as never);
    const [current, setCurrent] = createSignal<WorkerTask>(activeWorker);
    const [parentRounds, setParentRounds] = createSignal<readonly { worker_id: string }[]>([]);

    render(() => (
      <Show when={current()} keyed>
        {(w) => (
          <WorkerHistorySection
            worker={() => w}
            onSelect={vi.fn()}
            onRoundsChange={(rows) => setParentRounds(rows)}
          />
        )}
      </Show>
    ));

    const loadEarlierA = await screen.findByRole("button", { name: /load earlier/i });
    flush(() => fireEvent.click(loadEarlierA));
    expect(signalA).toBeDefined();
    expect(signalA?.aborted).toBe(false);

    // Keyed switch A -> B while A's earlier page is still in flight.
    flush(() => setCurrent(workerB));
    await waitFor(() => expect(parentRounds().map((r) => r.worker_id)).toEqual(["job-b2"]));
    expect(signalA?.aborted).toBe(true);

    // Resolve A's deferred page last: parent rounds must stay on B's rounds.
    resolveLateA({
      worker_id: "rec-1",
      name: "reviewer-alpha",
      agent_type: "reviewer",
      state: "delivered",
      messages: [],
      rounds: [{ ordinal: 1, worker_id: "job-1", status: "complete", created_at: "2026-11-15T01:01:00Z" }],
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(parentRounds().map((r) => r.worker_id)).toEqual(["job-b2"]);
  });

  it("handles 0 and exact page-boundary (20/20) histories without offering Load earlier", async () => {
    const makeMessages = (count: number) =>
      Array.from({ length: count }, (_, i) => ({
        seq: i + 1,
        sender_role: "coordinator" as const,
        round_ordinal: 1,
        body: `Message ${i + 1}`,
        delivered: true,
        created_at: "2026-11-15T01:00:00Z",
      }));
    const makeRounds = (count: number) =>
      Array.from({ length: count }, (_, i) => ({
        ordinal: i + 1,
        worker_id: `job-${i + 1}`,
        status: "complete" as const,
        created_at: "2026-11-15T01:00:00Z",
      }));

    // Empty (0/0) history: no Load earlier button.
    const emptyFetch = vi.fn().mockResolvedValue({
      worker_id: "rec-1",
      name: "reviewer-alpha",
      agent_type: "reviewer",
      state: "delivered",
      messages: [],
      rounds: [],
    } satisfies WorkerHistoryResponse);
    setLycaonClientForTest({ getWorkerHistory: emptyFetch } as never);
    const { unmount } = render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);
    await waitFor(() => expect(emptyFetch).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();
    unmount();

    // Exact 20-message / 20-round boundary: no older cursors returned, no Load earlier button.
    const exactFetch = vi.fn().mockResolvedValue({
      worker_id: "rec-1",
      name: "reviewer-alpha",
      agent_type: "reviewer",
      state: "delivered",
      messages: makeMessages(20),
      rounds: makeRounds(20),
    } satisfies WorkerHistoryResponse);
    setLycaonClientForTest({ getWorkerHistory: exactFetch } as never);
    render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(20));
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(20);
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();
  });

  it("terminates after longest stream in both asymmetric directions (21/41 and 41/21) without reintroducing newly arrived rows or resurrecting exhausted cursors on refresh", async () => {
    const makeMsg = (seq: number) => ({
      seq,
      sender_role: "coordinator" as const,
      round_ordinal: 1,
      body: `Msg #${seq}`,
      delivered: true,
      created_at: "2026-11-15T01:00:00Z",
    });
    const makeRound = (ordinal: number) => ({
      ordinal,
      worker_id: `job-${ordinal}`,
      status: "complete" as const,
      created_at: "2026-11-15T01:00:00Z",
    });

    const createNewestFirstHost = (initialMsgs: number, initialRounds: number) => {
      const allMsgs = Array.from({ length: initialMsgs }, (_, i) => makeMsg(i + 1));
      const allRounds = Array.from({ length: initialRounds }, (_, i) => makeRound(i + 1));
      const calls: Array<{ before?: number; beforeRound?: number }> = [];
      const getWorkerHistory = vi.fn(
        async (_pid: string, opts: { before?: number; beforeRound?: number; limit?: number }) => {
          calls.push({ before: opts.before, beforeRound: opts.beforeRound });
          const limit = opts.limit ?? 20;
          const eligibleMsgs = opts.before ? allMsgs.filter((m) => m.seq < opts.before!) : allMsgs;
          const msgSlice = eligibleMsgs.slice(-limit);
          const nextBefore = eligibleMsgs.length > limit ? msgSlice[0]!.seq : undefined;

          const eligibleRounds = opts.beforeRound
            ? allRounds.filter((r) => r.ordinal < opts.beforeRound!)
            : allRounds;
          const roundSlice = eligibleRounds.slice(-limit);
          const nextBeforeRound = eligibleRounds.length > limit ? roundSlice[0]!.ordinal : undefined;

          return {
            worker_id: "rec-1",
            name: "reviewer-alpha",
            agent_type: "reviewer",
            state: "delivered",
            before: nextBefore,
            before_round: nextBeforeRound,
            messages: msgSlice,
            rounds: roundSlice,
          } satisfies WorkerHistoryResponse;
        },
      );
      return { allMsgs, allRounds, calls, getWorkerHistory };
    };

    // Direction A: 21 messages (2 pages) & 41 rounds (3 pages).
    const hostA = createNewestFirstHost(21, 41);
    setLycaonClientForTest({ getWorkerHistory: hostA.getWorkerHistory } as never);
    const [workerA, setWorkerA] = createSignal<WorkerTask>(activeWorker);
    const { unmount: unmountA } = render(() => <WorkerHistorySection worker={workerA} onSelect={vi.fn()} />);

    const btnA = await screen.findByRole("button", { name: /load earlier/i });
    expect(screen.getAllByTestId("worker-history-message")).toHaveLength(20);
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(20);

    // Click 1: messages exhaust (21/21), rounds advance to page 2 (40/41).
    flush(() => fireEvent.click(btnA));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(21));
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(40);

    // Simulate a newly arrived message on the host before Click 2; because messages
    // are exhausted, omitting `before` causes the host to return newest messages
    // including seq=99, which loadEarlier must discard.
    hostA.allMsgs.push(makeMsg(99));

    // Click 2: rounds finish (41/41); button must disappear after 3 total calls (not 6).
    flush(() => fireEvent.click(btnA));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(41));
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());
    expect(hostA.calls).toEqual([
      { before: undefined, beforeRound: undefined },
      { before: 2, beforeRound: 22 },
      { before: undefined, beforeRound: 2 },
    ]);
    expect(screen.queryByText("Msg #99")).toBeNull();

    // Ordinary same-target refresh preserves real newest updates (Msg #99) while
    // keeping exhausted cursors exhausted (no Load earlier resurrection).
    flush(() => setWorkerA({ ...activeWorker, round: (activeWorker.round ?? 1) + 1 }));
    await waitFor(() => expect(screen.getByText("Msg #99")).toBeTruthy());
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();
    unmountA();

    // Direction B (reverse): 41 messages (3 pages) & 21 rounds (2 pages).
    const hostB = createNewestFirstHost(41, 21);
    setLycaonClientForTest({ getWorkerHistory: hostB.getWorkerHistory } as never);
    render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);

    const btnB = await screen.findByRole("button", { name: /load earlier/i });
    flush(() => fireEvent.click(btnB));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(21));
    expect(screen.getAllByTestId("worker-history-message")).toHaveLength(40);

    // Newly arrived round on host must not be reintroduced by older-messages page.
    hostB.allRounds.push(makeRound(99));

    flush(() => fireEvent.click(btnB));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(41));
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());
    expect(hostB.calls).toEqual([
      { before: undefined, beforeRound: undefined },
      { before: 22, beforeRound: 2 },
      { before: 2, beforeRound: undefined },
    ]);
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(21);
  });

  it("resets exhaustion and cursors when the same worker ID is viewed across session or project changes", async () => {
    const getWorkerHistory = vi.fn(async (pid: string, opts: { sessionId: string; before?: number }) => {
      if (pid === "proj-1" && opts.sessionId === "sess-1") {
        // First context is immediately exhausted (no cursors).
        return {
          worker_id: "rec-1",
          name: "reviewer-alpha",
          agent_type: "reviewer",
          state: "delivered",
          messages: [
            {
              seq: 1,
              sender_role: "coordinator",
              round_ordinal: 1,
              body: "Session 1 message.",
              delivered: true,
              created_at: "2026-11-15T01:00:00Z",
            },
          ],
          rounds: [{ ordinal: 1, worker_id: "job-1", status: "complete", created_at: "2026-11-15T01:00:00Z" }],
        } satisfies WorkerHistoryResponse;
      }
      // Second context (same worker_record_id, different session/project) has earlier pages.
      return {
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        before: opts.before ? undefined : 10,
        messages: [
          {
            seq: opts.before ? 9 : 10,
            sender_role: "coordinator",
            round_ordinal: 1,
            body: opts.before ? "Session 2 older message." : "Session 2 newest message.",
            delivered: true,
            created_at: "2026-11-15T01:00:00Z",
          },
        ],
        rounds: [{ ordinal: 1, worker_id: "job-1", status: "complete", created_at: "2026-11-15T01:00:00Z" }],
      } satisfies WorkerHistoryResponse;
    });

    setLycaonClientForTest({ getWorkerHistory } as never);
    const [current, setCurrent] = createSignal<WorkerTask>(activeWorker);
    render(() => <WorkerHistorySection worker={current} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getByText("Session 1 message.")).toBeTruthy());
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();

    // Switch session + project while keeping the exact same worker_record_id / id.
    flush(() =>
      setCurrent({
        ...activeWorker,
        project_id: "proj-2",
        parent_session_id: "sess-2",
      }),
    );

    const btn = await screen.findByRole("button", { name: /load earlier/i });
    expect(screen.getByText("Session 2 newest message.")).toBeTruthy();
    flush(() => fireEvent.click(btn));
    expect(await screen.findByText("Session 2 older message.")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());
  });

  it("offers Load earlier and fetches the gap when more than one page of new messages or rounds arrives after exhaustion", async () => {
    const makeMsg = (seq: number) => ({
      seq,
      sender_role: "coordinator" as const,
      round_ordinal: 1,
      body: `Gap Msg #${seq}`,
      delivered: true,
      created_at: "2026-11-15T01:00:00Z",
    });
    const makeRound = (ordinal: number) => ({
      ordinal,
      worker_id: `gap-job-${ordinal}`,
      status: "complete" as const,
      created_at: "2026-11-15T01:00:00Z",
    });
    const createHost = (initialMsgs: number, initialRounds: number) => {
      const allMsgs = Array.from({ length: initialMsgs }, (_, i) => makeMsg(i + 1));
      const allRounds = Array.from({ length: initialRounds }, (_, i) => makeRound(i + 1));
      const calls: Array<{ before?: number; beforeRound?: number }> = [];
      const getWorkerHistory = vi.fn(
        async (_pid: string, opts: { before?: number; beforeRound?: number; limit?: number }) => {
          calls.push({ before: opts.before, beforeRound: opts.beforeRound });
          const limit = opts.limit ?? 20;
          const eligibleMsgs = opts.before ? allMsgs.filter((m) => m.seq < opts.before!) : allMsgs;
          const msgSlice = eligibleMsgs.slice(-limit);
          const nextBefore = eligibleMsgs.length > limit ? msgSlice[0]!.seq : undefined;

          const eligibleRounds = opts.beforeRound
            ? allRounds.filter((r) => r.ordinal < opts.beforeRound!)
            : allRounds;
          const roundSlice = eligibleRounds.slice(-limit);
          const nextBeforeRound = eligibleRounds.length > limit ? roundSlice[0]!.ordinal : undefined;

          return {
            worker_id: "rec-1",
            name: "reviewer-alpha",
            agent_type: "reviewer",
            state: "delivered",
            before: nextBefore,
            before_round: nextBeforeRound,
            messages: msgSlice,
            rounds: roundSlice,
          } satisfies WorkerHistoryResponse;
        },
      );
      return { allMsgs, allRounds, calls, getWorkerHistory };
    };

    // Messages: 1 row (exhausted), then 21 new messages arrive -> gap at seq 2.
    const msgHost = createHost(1, 1);
    setLycaonClientForTest({ getWorkerHistory: msgHost.getWorkerHistory } as never);
    const [msgWorker, setMsgWorker] = createSignal<WorkerTask>(activeWorker);
    const { unmount: unmountMsg } = render(() => <WorkerHistorySection worker={msgWorker} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1));
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();

    for (let seq = 2; seq <= 22; seq++) msgHost.allMsgs.push(makeMsg(seq));
    flush(() => setMsgWorker({ ...activeWorker, round: (activeWorker.round ?? 1) + 1 }));

    const msgLoadMore = await screen.findByRole("button", { name: /load earlier/i });
    expect(screen.getAllByTestId("worker-history-message")).toHaveLength(21);
    expect(screen.queryByText("Gap Msg #2")).toBeNull();

    flush(() => fireEvent.click(msgLoadMore));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(22));
    expect(screen.getByText("Gap Msg #2")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());
    expect(msgHost.calls).toEqual([
      { before: undefined, beforeRound: undefined },
      { before: undefined, beforeRound: undefined },
      { before: 3, beforeRound: undefined },
    ]);
    unmountMsg();

    // Rounds: 1 row (exhausted), then 21 new rounds arrive -> gap at ordinal 2.
    const roundHost = createHost(1, 1);
    setLycaonClientForTest({ getWorkerHistory: roundHost.getWorkerHistory } as never);
    const [roundWorker, setRoundWorker] = createSignal<WorkerTask>(activeWorker);
    const { unmount: unmountRound } = render(() => <WorkerHistorySection worker={roundWorker} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(1));
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();

    for (let ordinal = 2; ordinal <= 22; ordinal++) roundHost.allRounds.push(makeRound(ordinal));
    flush(() => setRoundWorker({ ...activeWorker, round: (activeWorker.round ?? 1) + 1 }));

    const roundLoadMore = await screen.findByRole("button", { name: /load earlier/i });
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(21);
    expect(
      screen.getAllByTestId("worker-history-round").some((el) => el.getAttribute("data-round-job-id") === "gap-job-2"),
    ).toBe(false);

    flush(() => fireEvent.click(roundLoadMore));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(22));
    expect(
      screen.getAllByTestId("worker-history-round").some((el) => el.getAttribute("data-round-job-id") === "gap-job-2"),
    ).toBe(true);
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());
    expect(roundHost.calls).toEqual([
      { before: undefined, beforeRound: undefined },
      { before: undefined, beforeRound: undefined },
      { before: undefined, beforeRound: 3 },
    ]);
    unmountRound();

    // Multi-page exhausted tail (21 rows), then 25 new rows arrive -> stops once loadEarlier touches existing rows.
    const tailHost = createHost(21, 21);
    setLycaonClientForTest({ getWorkerHistory: tailHost.getWorkerHistory } as never);
    const [tailWorker, setTailWorker] = createSignal<WorkerTask>(activeWorker);
    render(() => <WorkerHistorySection worker={tailWorker} onSelect={vi.fn()} />);

    const initialBtn = await screen.findByRole("button", { name: /load earlier/i });
    flush(() => fireEvent.click(initialBtn));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(21));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(21));
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());

    for (let i = 22; i <= 46; i++) {
      tailHost.allMsgs.push(makeMsg(i));
      tailHost.allRounds.push(makeRound(i));
    }
    flush(() => setTailWorker({ ...activeWorker, round: (activeWorker.round ?? 1) + 1 }));

    const gapBtn = await screen.findByRole("button", { name: /load earlier/i });
    flush(() => fireEvent.click(gapBtn));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(46));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-round")).toHaveLength(46));
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());
    expect(tailHost.calls).toEqual([
      { before: undefined, beforeRound: undefined },
      { before: 2, beforeRound: 2 },
      { before: undefined, beforeRound: undefined },
      { before: 27, beforeRound: 27 },
    ]);
  });

  it("offers Load earlier and fetches the gap when a refresh page is shortened by size before touching existing rows", async () => {
    const makeMsg = (seq: number) => ({
      seq,
      sender_role: "coordinator" as const,
      round_ordinal: 1,
      body: `Sized Msg #${seq}`,
      delivered: true,
      created_at: "2026-11-15T01:00:00Z",
    });
    const makeRound = (ordinal: number) => ({
      ordinal,
      worker_id: `sized-job-${ordinal}`,
      status: "complete" as const,
      created_at: "2026-11-15T01:00:00Z",
    });

    const calls: Array<{ before?: number; beforeRound?: number }> = [];
    let callIndex = 0;
    const getWorkerHistory = vi.fn(
      async (_pid: string, opts: { before?: number; beforeRound?: number }) => {
        calls.push({ before: opts.before, beforeRound: opts.beforeRound });
        callIndex += 1;
        if (callIndex === 1) {
          // Initial exhausted load: 1 message and 1 round.
          return {
            worker_id: "rec-1",
            name: "reviewer-alpha",
            agent_type: "reviewer",
            state: "delivered",
            messages: [makeMsg(1)],
            rounds: [makeRound(1)],
          } satisfies WorkerHistoryResponse;
        }
        if (callIndex === 2) {
          // Refresh returns a size-capped page of only 2 items (< limit=20) with cursors,
          // leaving rows 2..4 missing between the new page (5..6) and loaded row 1.
          return {
            worker_id: "rec-1",
            name: "reviewer-alpha",
            agent_type: "reviewer",
            state: "delivered",
            before: 5,
            before_round: 5,
            messages: [makeMsg(5), makeMsg(6)],
            rounds: [makeRound(5), makeRound(6)],
          } satisfies WorkerHistoryResponse;
        }
        // Load earlier fills the gap (2..4) and touches existing row 1.
        return {
          worker_id: "rec-1",
          name: "reviewer-alpha",
          agent_type: "reviewer",
          state: "delivered",
          messages: [makeMsg(1), makeMsg(2), makeMsg(3), makeMsg(4)],
          rounds: [makeRound(1), makeRound(2), makeRound(3), makeRound(4)],
        } satisfies WorkerHistoryResponse;
      },
    );

    setLycaonClientForTest({ getWorkerHistory } as never);
    const [worker, setWorker] = createSignal<WorkerTask>(activeWorker);
    render(() => <WorkerHistorySection worker={worker} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1));
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(1);
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();

    flush(() => setWorker({ ...activeWorker, round: (activeWorker.round ?? 1) + 1 }));

    const loadMore = await screen.findByRole("button", { name: /load earlier/i });
    expect(screen.getAllByTestId("worker-history-message")).toHaveLength(3);
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(3);
    expect(screen.queryByText("Sized Msg #3")).toBeNull();

    flush(() => fireEvent.click(loadMore));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(6));
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(6);
    expect(screen.getByText("Sized Msg #3")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull());
    expect(calls).toEqual([
      { before: undefined, beforeRound: undefined },
      { before: undefined, beforeRound: undefined },
      { before: 5, beforeRound: 5 },
    ]);
  });

  it("keeps Load earlier hidden when 1 new message or round arrives after exhaustion and touches existing rows", async () => {
    const makeMsg = (seq: number) => ({
      seq,
      sender_role: "coordinator" as const,
      round_ordinal: 1,
      body: `Control Msg #${seq}`,
      delivered: true,
      created_at: "2026-11-15T01:00:00Z",
    });
    const makeRound = (ordinal: number) => ({
      ordinal,
      worker_id: `control-job-${ordinal}`,
      status: "complete" as const,
      created_at: "2026-11-15T01:00:00Z",
    });
    const createHost = (initialCount: number) => {
      const allMsgs = Array.from({ length: initialCount }, (_, i) => makeMsg(i + 1));
      const allRounds = Array.from({ length: initialCount }, (_, i) => makeRound(i + 1));
      const getWorkerHistory = vi.fn(
        async (_pid: string, opts: { before?: number; beforeRound?: number; limit?: number }) => {
          const limit = opts.limit ?? 20;
          const eligibleMsgs = opts.before ? allMsgs.filter((m) => m.seq < opts.before!) : allMsgs;
          const msgSlice = eligibleMsgs.slice(-limit);
          const nextBefore = eligibleMsgs.length > limit ? msgSlice[0]!.seq : undefined;

          const eligibleRounds = opts.beforeRound
            ? allRounds.filter((r) => r.ordinal < opts.beforeRound!)
            : allRounds;
          const roundSlice = eligibleRounds.slice(-limit);
          const nextBeforeRound = eligibleRounds.length > limit ? roundSlice[0]!.ordinal : undefined;

          return {
            worker_id: "rec-1",
            name: "reviewer-alpha",
            agent_type: "reviewer",
            state: "delivered",
            before: nextBefore,
            before_round: nextBeforeRound,
            messages: msgSlice,
            rounds: roundSlice,
          } satisfies WorkerHistoryResponse;
        },
      );
      return { allMsgs, allRounds, getWorkerHistory };
    };

    // 1 existing row -> 1 new row arrives (no cursor returned, touches existing).
    const smallHost = createHost(1);
    setLycaonClientForTest({ getWorkerHistory: smallHost.getWorkerHistory } as never);
    const [smallWorker, setSmallWorker] = createSignal<WorkerTask>(activeWorker);
    const { unmount } = render(() => <WorkerHistorySection worker={smallWorker} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1));
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();

    smallHost.allMsgs.push(makeMsg(2));
    smallHost.allRounds.push(makeRound(2));
    flush(() => setSmallWorker({ ...activeWorker, round: (activeWorker.round ?? 1) + 1 }));

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(2));
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(2);
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();
    unmount();

    // 20 existing rows (exhausted) -> 1 new row arrives (server returns before=2/before_round=2, page touches 2..20).
    const boundaryHost = createHost(20);
    setLycaonClientForTest({ getWorkerHistory: boundaryHost.getWorkerHistory } as never);
    const [boundaryWorker, setBoundaryWorker] = createSignal<WorkerTask>(activeWorker);
    render(() => <WorkerHistorySection worker={boundaryWorker} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(20));
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();

    boundaryHost.allMsgs.push(makeMsg(21));
    boundaryHost.allRounds.push(makeRound(21));
    flush(() => setBoundaryWorker({ ...activeWorker, round: (activeWorker.round ?? 1) + 1 }));

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(21));
    expect(screen.getAllByTestId("worker-history-round")).toHaveLength(21);
    expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();
  });
});
