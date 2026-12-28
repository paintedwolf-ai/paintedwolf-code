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
});
