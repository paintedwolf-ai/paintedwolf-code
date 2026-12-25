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
            body: "Earlier note before start.",
            read: false,
            read_state: "unread",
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

  it("shows a failed load, keeps what was loaded, and loads it on the next try", async () => {
    const page = (seq: number, before?: number): WorkerHistoryResponse => ({
      worker_id: "rec-1",
      name: "reviewer-alpha",
      agent_type: "reviewer",
      state: "delivered",
      before,
      messages: [{
        seq, sender_role: "coordinator", round_ordinal: 1, body: `Note ${seq}.`,
        read: true, read_state: "read", created_at: "2026-11-15T01:04:00Z",
      }],
      rounds: [],
    });
    const getWorkerHistory = vi.fn()
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce(page(2, 2))
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce(page(1));
    setLycaonClientForTest({ getWorkerHistory } as never);
    render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getByRole("alert")).toBeTruthy());
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1));
    expect(screen.queryByRole("alert")).toBeNull();

    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() => expect(screen.getByRole("alert")).toBeTruthy());
    expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1);
    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(2));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("says which ended round left its changes in its workspace", async () => {
    const failed = { worker_id: "job-1", status: "failed" as const, failure: { message: "Provider unavailable." }, created_at: "2026-11-15T01:01:00Z" };
    setLycaonClientForTest({
      getWorkerHistory: vi.fn().mockResolvedValue({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "delivered",
        messages: [],
        rounds: [
          { ...failed, ordinal: 1, result: { summary: "", change_report: { changes_in_workspace: "worker-1.1" } } },
          { ...failed, ordinal: 2, worker_id: "job-2", result: { summary: "", change_report: { changed_paths: ["src/a.ts"] } } },
        ],
      }),
    } as never);

    render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);
    const note = await screen.findByTestId("worker-round-changes-in-workspace");
    expect(note.closest("[data-round-job-id]")?.getAttribute("data-round-job-id")).toBe("job-1");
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

  it("shows a reply badge only when wire reply_state is present and labels ended as Closed without a reply", async () => {
    setLycaonClientForTest({
      getWorkerHistory: vi.fn().mockResolvedValue({
        worker_id: "rec-1",
        name: "reviewer-alpha",
        agent_type: "reviewer",
        state: "closed",
        messages: [
          {
            seq: 1,
            sender_role: "worker",
            round_ordinal: 1,
            body: "Question without wire reply_state.",
            needs_reply: true,
            read: true,
            read_state: "read",
            read_at: "2026-11-15T01:01:00Z",
            created_at: "2026-11-15T01:00:00Z",
          },
          {
            seq: 2,
            sender_role: "worker",
            round_ordinal: 1,
            body: "Question left unanswered on close.",
            needs_reply: true,
            reply_state: "ended",
            read: true,
            read_state: "read",
            read_at: "2026-11-15T01:02:00Z",
            created_at: "2026-11-15T01:01:30Z",
          },
        ],
        rounds: [],
      } satisfies WorkerHistoryResponse),
    } as never);

    const view = render(() => <WorkerHistorySection worker={() => activeWorker} onSelect={vi.fn()} />);
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(2));
    const replyBadges = screen.getAllByTestId("worker-message-reply-state");
    expect(replyBadges).toHaveLength(1);
    expect(replyBadges[0]?.textContent).toBe("Closed without a reply");
    expect(view.container.querySelector("[data-tone]")).toBeNull();
  });

  it("maintains an unbroken newest-ending run in current state across refresh failure, abort, revision reset, worker switch, and earlier-page races", async () => {
    type Deferred = {
      kind: "refresh" | "earlier";
      worker: string;
      before?: number;
      beforeRound?: number;
      signal?: AbortSignal;
      snapshot: WorkerHistoryResponse;
      resolve: (page: WorkerHistoryResponse) => void;
      reject: (err: Error) => void;
    };

    type WorkerStore = {
      id: string;
      name: string;
      revision: number;
      latestSeq: number;
      latestRound: number;
      readThrough: number;
    };

    const pageSize = 2;
    const makeStore = (
      id: string,
      name: string,
      latestSeq: number,
      latestRound: number,
    ): WorkerStore => ({
      id,
      name,
      revision: 1,
      latestSeq,
      latestRound,
      readThrough: 2,
    });
    const buildPage = (
      st: WorkerStore,
      before?: number,
      beforeRound?: number,
    ): WorkerHistoryResponse => {
      const msgUpper = before && before > 0 ? Math.min(before - 1, st.latestSeq) : st.latestSeq;
      const msgLower = Math.max(1, msgUpper - pageSize + 1);
      const messages = [];
      for (let seq = msgLower; seq <= msgUpper; seq += 1) {
        const isRead = seq <= st.readThrough;
        messages.push({
          seq,
          sender_role: "coordinator" as const,
          round_ordinal: 1,
          body: `${st.name} msg ${seq}`,
          read: isRead,
          read_state: isRead ? ("read" as const) : ("unread" as const),
          ...(isRead ? { read_at: `2026-11-15T01:0${seq}:00Z` } : {}),
          created_at: `2026-11-15T01:00:${String(seq).padStart(2, "0")}Z`,
        });
      }
      const roundUpper =
        beforeRound && beforeRound > 0 ? Math.min(beforeRound - 1, st.latestRound) : st.latestRound;
      const roundLower = Math.max(1, roundUpper - pageSize + 1);
      const rounds = [];
      for (let ordinal = roundLower; ordinal <= roundUpper; ordinal += 1) {
        rounds.push({
          ordinal,
          worker_id: `${st.id}-job-${ordinal}`,
          status: "complete" as const,
          created_at: `2026-11-15T01:00:${String(ordinal).padStart(2, "0")}Z`,
        });
      }
      return {
        worker_id: st.id,
        name: st.name,
        agent_type: "reviewer",
        state: "working",
        before: msgLower > 1 ? msgLower : undefined,
        before_round: roundLower > 1 ? roundLower : undefined,
        messages,
        rounds,
      };
    };

    const makeBoardFor = (stores: Record<string, WorkerStore>): BoardView => ({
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
      workers: Object.values(stores).map((st) => ({
        worker_id: st.id,
        name: st.name,
        agent_type: "reviewer",
        state: "working",
        round: st.latestRound,
        unread_message_count: 0,
        replies_waiting: 0,
        message_history_revision: st.revision,
      })),
    });

    const flushMicrotasks = async () => {
      for (let i = 0; i < 6; i += 1) await Promise.resolve();
    };

    const readLoadedBounds = (view: HTMLElement, st: WorkerStore) => {
      const msgItems = [...view.querySelectorAll<HTMLElement>('[data-testid="worker-history-message"]')];
      expect(msgItems.length).toBeGreaterThan(0);
      const seqs = msgItems.map((el) => Number(el.getAttribute("data-message-seq")));
      expect(seqs[seqs.length - 1]).toBe(st.latestSeq);
      for (let i = 1; i < seqs.length; i += 1) {
        expect(seqs[i]).toBe(seqs[i - 1]! + 1);
      }
      for (const el of msgItems) {
        const seq = Number(el.getAttribute("data-message-seq"));
        expect(el.textContent).toContain(`${st.name} msg ${seq}`);
        const wantState = seq <= st.readThrough ? "read" : "unread";
        expect(el.getAttribute("data-read-state")).toBe(wantState);
      }

      const roundItems = [...view.querySelectorAll<HTMLElement>('[data-testid="worker-history-round"]')];
      expect(roundItems.length).toBeGreaterThan(0);
      const roundPrefix = `${st.id}-job-`;
      const ordinals = roundItems.map((el) => {
        const jobId = el.getAttribute("data-round-job-id") ?? "";
        expect(jobId.startsWith(roundPrefix)).toBe(true);
        const ordinal = Number(jobId.slice(roundPrefix.length));
        expect(el.querySelector(".den-worker-history-sender")?.textContent).toBe(`Round ${ordinal}`);
        return ordinal;
      });
      expect(ordinals[ordinals.length - 1]).toBe(st.latestRound);
      for (let i = 1; i < ordinals.length; i += 1) {
        expect(ordinals[i]).toBe(ordinals[i - 1]! + 1);
      }
      return { seqs, ordinals };
    };

    const scenarios: Array<{
      name: string;
      run: (ctx: {
        stores: Record<string, WorkerStore>;
        inflight: Deferred[];
        currentWorker: () => WorkerStore;
        bumpRevision: (id: string, addMsgs: number, readDelta: number) => void;
        bumpStatus: () => void;
        switchWorker: (id: string) => void;
        clickEarlier: () => void;
        hasLoadMore: () => boolean;
        resolveNext: (kind: "refresh" | "earlier") => Promise<void>;
        rejectNext: (kind: "refresh" | "earlier") => Promise<void>;
      }) => Promise<void>;
    }> = [
      {
        name: "lost-reset after failed refresh",
        run: async (c) => {
          await c.resolveNext("refresh");
          c.clickEarlier();
          await c.resolveNext("earlier");
          c.bumpRevision("rec-1", 0, 4);
          await c.rejectNext("refresh");
          c.bumpStatus();
          await c.resolveNext("refresh");
        },
      },
      {
        name: "lost-reset after aborted refresh",
        run: async (c) => {
          await c.resolveNext("refresh");
          c.clickEarlier();
          await c.resolveNext("earlier");
          c.bumpRevision("rec-1", 0, 4);
          c.bumpStatus(); // aborts the revision-bump refresh in flight
          await c.resolveNext("refresh");
        },
      },
      {
        name: "late earlier page discarded after revision reset prevents hole",
        run: async (c) => {
          await c.resolveNext("refresh"); // 5..6, before 5
          c.clickEarlier(); // requests 3..4, before 3
          c.bumpRevision("rec-1", 2, 2); // now 7..8, before 7
          await c.resolveNext("refresh"); // resets to 7..8
          await c.resolveNext("earlier"); // late 3..4 must be discarded (no 5..6 hole)
        },
      },
      {
        name: "late earlier page discarded after worker switch",
        run: async (c) => {
          await c.resolveNext("refresh"); // rec-1 5..6
          c.clickEarlier(); // rec-1 3..4 in flight
          c.switchWorker("rec-2");
          await c.resolveNext("refresh"); // rec-2 newest page
          await c.resolveNext("earlier"); // late rec-1 3..4 must be discarded
        },
      },
      {
        name: "refresh after rounds reach start keeps cursor cleared until worker switch",
        run: async (c) => {
          await c.resolveNext("refresh"); // rec-1: msgs 5..6, rounds 3..4
          c.clickEarlier();
          await c.resolveNext("earlier"); // rec-1: msgs 3..4, rounds 1..2 (rounds done)
          c.bumpStatus();
          await c.resolveNext("refresh"); // must not restore beforeRound
          c.clickEarlier();
          await c.resolveNext("earlier"); // rec-1: msgs 1..2 (all done)
          c.bumpStatus();
          await c.resolveNext("refresh"); // button stays gone
          expect(c.hasLoadMore()).toBe(false);
          c.switchWorker("rec-2"); // worker switch starts rounds cursor again
          await c.resolveNext("refresh");
          expect(c.hasLoadMore()).toBe(true);
        },
      },
      {
        name: "deterministic pseudo-random interleavings",
        run: async (c) => {
          let seed = 0x517cc1b7;
          const nextRand = () => {
            seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
            return seed;
          };
          await c.resolveNext("refresh");
          for (let step = 0; step < 30; step += 1) {
            const op = nextRand() % 7;
            if (op === 0) {
              c.clickEarlier();
            } else if (op === 1) {
              const id = c.currentWorker().id;
              c.bumpRevision(id, nextRand() % 3, nextRand() % 2);
            } else if (op === 2) {
              c.bumpStatus();
            } else if (op === 3) {
              c.switchWorker(c.currentWorker().id === "rec-1" ? "rec-2" : "rec-1");
            } else if (op === 4) {
              await c.resolveNext("refresh");
            } else if (op === 5) {
              await c.rejectNext("refresh");
            } else {
              await c.resolveNext("earlier");
            }
          }
          // Drain all remaining in-flight requests, then trigger one clean refresh to settle.
          while (c.inflight.length > 0) {
            const next = c.inflight.shift()!;
            next.resolve(next.snapshot);
            await flushMicrotasks();
          }
          c.bumpStatus();
          while (c.inflight.length > 0) {
            const next = c.inflight.shift()!;
            next.resolve(next.snapshot);
            await flushMicrotasks();
          }
        },
      },
    ];

    for (const scenario of scenarios) {
      const stores: Record<string, WorkerStore> = {
        // rec-1 needs more message pages than round pages (3 vs 2);
        // rec-2 needs more round pages than message pages (4 vs 2).
        "rec-1": makeStore("rec-1", "worker-one", 6, 4),
        "rec-2": makeStore("rec-2", "worker-two", 4, 8),
      };
      const storeOf = (id: string): WorkerStore => {
        const found = stores[id];
        if (!found) throw new Error(`unknown worker store ${id}`);
        return found;
      };
      const inflight: Deferred[] = [];
      const getWorkerHistory = vi.fn(
        (
          _pid: string,
          query: { sessionId: string; worker: string; before?: number; beforeRound?: number },
          opts?: { signal?: AbortSignal },
        ) => {
          const st = storeOf(query.worker);
          const snapshot = buildPage(st, query.before, query.beforeRound);
          return new Promise<WorkerHistoryResponse>((resolve, reject) => {
            const entry: Deferred = {
              kind: query.before || query.beforeRound ? "earlier" : "refresh",
              worker: query.worker,
              before: query.before,
              beforeRound: query.beforeRound,
              signal: opts?.signal,
              snapshot,
              resolve,
              reject,
            };
            inflight.push(entry);
          });
        },
      );
      setLycaonClientForTest({ getWorkerHistory } as never);

      let statusToggle = false;
      const makeTask = (st: WorkerStore): WorkerTask => ({
        ...activeWorker,
        id: `job-${st.id}`,
        label: st.name,
        worker_record_id: st.id,
        worker_name: st.name,
        status: statusToggle ? "complete" : "running",
      });
      const [task, setTask] = createSignal<WorkerTask>(makeTask(storeOf("rec-1")));
      const [board, setBoard] = createSignal<BoardView>(makeBoardFor(stores));

      const view = render(() => (
        <WorkerHistorySection worker={task} board={board} onSelect={vi.fn()} />
      ));
      await flushMicrotasks();

      const clickEarlier = () => {
        const btn = view.container.querySelector<HTMLButtonElement>('[data-testid="worker-history-load-more"]');
        if (btn && !btn.disabled) flush(() => fireEvent.click(btn));
      };
      const resolveNext = async (kind: "refresh" | "earlier") => {
        const idx = inflight.findIndex((d) => d.kind === kind && !d.signal?.aborted);
        if (idx >= 0) {
          const [item] = inflight.splice(idx, 1);
          if (item) {
            item.resolve(item.snapshot);
            await flushMicrotasks();
          }
        }
      };

      await scenario.run({
        stores,
        inflight,
        currentWorker: () => storeOf(task().worker_record_id!),
        bumpRevision: (id, addMsgs, readDelta) => {
          const st = storeOf(id);
          st.latestSeq += addMsgs;
          st.readThrough = Math.min(st.latestSeq, st.readThrough + readDelta);
          st.revision += 1;
          flush(() => setBoard(makeBoardFor(stores)));
        },
        bumpStatus: () => {
          statusToggle = !statusToggle;
          flush(() => setTask(makeTask(storeOf(task().worker_record_id!))));
        },
        switchWorker: (id) => {
          flush(() => setTask(makeTask(storeOf(id))));
        },
        clickEarlier,
        hasLoadMore: () =>
          Boolean(view.container.querySelector('[data-testid="worker-history-load-more"]')),
        resolveNext,
        rejectNext: async (kind) => {
          const idx = inflight.findIndex((d) => d.kind === kind && !d.signal?.aborted);
          if (idx >= 0) {
            const [item] = inflight.splice(idx, 1);
            if (item) {
              item.reject(new Error("transient network error"));
              await flushMicrotasks();
            }
          }
        },
      });

      const settledWorker = storeOf(task().worker_record_id!);
      const { seqs: settledSeqs, ordinals: settledOrdinals } = readLoadedBounds(
        view.container,
        settledWorker,
      );
      const pagesLeft = Math.max(
        Math.ceil((settledSeqs[0]! - 1) / pageSize),
        Math.ceil((settledOrdinals[0]! - 1) / pageSize),
      );
      let clicks = 0;
      while (view.container.querySelector('[data-testid="worker-history-load-more"]')) {
        clicks += 1;
        expect(clicks).toBeLessThanOrEqual(pagesLeft);
        clickEarlier();
        await resolveNext("earlier");
      }
      expect(clicks).toBe(pagesLeft);
      const { seqs: finalSeqs, ordinals: finalOrdinals } = readLoadedBounds(
        view.container,
        settledWorker,
      );
      expect(finalSeqs).toEqual(Array.from({ length: settledWorker.latestSeq }, (_, i) => i + 1));
      expect(finalOrdinals).toEqual(
        Array.from({ length: settledWorker.latestRound }, (_, i) => i + 1),
      );
      view.unmount();
    }
  });

  it("keeps the latest-page error and Try again button when Load earlier runs, and keeps the earlier-page error when latest refreshes", async () => {
    const page2: WorkerHistoryResponse = {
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
          body: "Latest message.",
          read: false,
          read_state: "unread",
          created_at: "2026-11-15T01:04:00Z",
        },
      ],
      rounds: [],
    };
    const page1: WorkerHistoryResponse = {
      worker_id: "rec-1",
      name: "reviewer-alpha",
      agent_type: "reviewer",
      state: "working",
      messages: [
        {
          seq: 1,
          sender_role: "coordinator",
          round_ordinal: 1,
          body: "Earlier message.",
          read: true,
          read_state: "read",
          read_at: "2026-11-15T01:01:00Z",
          created_at: "2026-11-15T01:00:00Z",
        },
      ],
      rounds: [],
    };

    // Order 1: latest refresh fails, then Load earlier succeeds -> latest error & Try again remain.
    const getWorkerHistory1 = vi
      .fn()
      .mockResolvedValueOnce(page2)
      .mockRejectedValueOnce(new Error("latest refresh failed"))
      .mockResolvedValueOnce(page1);
    setLycaonClientForTest({ getWorkerHistory: getWorkerHistory1 } as never);
    const [worker1, setWorker1] = createSignal<WorkerTask>({ ...activeWorker, status: "running" });
    const view1 = render(() => <WorkerHistorySection worker={worker1} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1));
    // Trigger latest refresh failure by changing status (same revision -> keeps pagination).
    setWorker1({ ...activeWorker, status: "complete" });
    await waitFor(() => expect(screen.getByText("The history could not be loaded.")).toBeTruthy());
    expect(screen.getByText("Try again")).toBeTruthy();

    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(2));
    // Latest error and Try again must still be shown.
    expect(screen.getByText("The history could not be loaded.")).toBeTruthy();
    expect(screen.getByText("Try again")).toBeTruthy();
    view1.unmount();

    // Order 2: Load earlier fails, then latest refresh succeeds (same revision) -> earlier error remains.
    const getWorkerHistory2 = vi
      .fn()
      .mockResolvedValueOnce(page2)
      .mockRejectedValueOnce(new Error("earlier page failed"))
      .mockResolvedValueOnce(page2);
    setLycaonClientForTest({ getWorkerHistory: getWorkerHistory2 } as never);
    const [worker2, setWorker2] = createSignal<WorkerTask>({ ...activeWorker, status: "running" });
    const view2 = render(() => <WorkerHistorySection worker={worker2} onSelect={vi.fn()} />);

    await waitFor(() => expect(screen.getAllByTestId("worker-history-message")).toHaveLength(1));
    fireEvent.click(screen.getByTestId("worker-history-load-more"));
    await waitFor(() => expect(screen.getByText("Earlier history could not be loaded.")).toBeTruthy());

    setWorker2({ ...activeWorker, status: "complete" });
    await waitFor(() => expect(getWorkerHistory2).toHaveBeenCalledTimes(3));
    expect(screen.getByText("Earlier history could not be loaded.")).toBeTruthy();
    view2.unmount();
  });
});
