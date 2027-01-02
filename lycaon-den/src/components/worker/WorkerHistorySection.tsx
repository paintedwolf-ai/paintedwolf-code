import {
  For,
  Show,
  createEffect,
  createMemo,
  createSignal,
  onCleanup,
  type Accessor,
} from "solid-js";
import type { JSX } from "@solidjs/web";
import type {
  BoardView,
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerTask,
} from "../../api/types.ts";
import {
  WORKER_HISTORY_PAGE_LIMIT,
  mergeWorkerHistoryMessages,
  mergeWorkerHistoryRounds,
  resolveHistoryFocusElement,
  workerHistorySectionId,
  workerHistorySenderLabel,
  workerInstructionStatusLabel,
  workerRoundDisposition,
  type WorkerHistoryFocusTarget,
} from "../../chat/worker/worker-history-model.ts";
import { workerHistorySubject } from "../../chat/worker/worker-identity.ts";
import { formatSentenceCase } from "../../format/format-sentence-case.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { revealDrawerTranscriptEntry } from "../../shell/drawer-transcript-scroll.ts";
import { boardWorkerForTask } from "../../store/workers-board-sync.ts";
import { WorkerSummarySection } from "./WorkerSummarySection.tsx";
import { WorkerTranscriptSection } from "./WorkerTranscriptSection.tsx";
import { WORKER_MESSAGE_SENDER_ROLE } from "../../api/vocab.generated.ts";

export type { WorkerHistoryFocusTarget };

function createHistoryStream<T>(
  merge: (existing: readonly T[], incoming: readonly T[]) => T[],
  key: (row: T) => number,
  onChange?: (rows: readonly T[]) => void,
) {
  const [rows, setRows] = createSignal<T[]>([]);
  const [gaps, setGaps] = createSignal<number[]>([]);

  function reset() {
    setGaps([]);
    setRows([]);
    onChange?.([]);
  }

  function receive(incoming: readonly T[], next = 0, requested?: number) {
    if (requested !== undefined && !gaps().includes(requested)) return;
    // A page covers the rows below its request down to its oldest row.
    // Preserve gaps outside that span, including ones opened by a newer refresh.
    const remaining = gaps().filter((cursor) => cursor > (requested ?? Infinity) || cursor <= next);
    if (next > 0 && !remaining.includes(next) && !rows().some((row) => key(row) === next)) {
      remaining.push(next);
    }
    setGaps(remaining.sort((a, b) => b - a));
    const combined = merge(rows(), incoming);
    setRows(combined);
    onChange?.(combined);
  }

  return { rows, reset, receive, before: () => gaps()[0] };
}

export function WorkerHistorySection(props: {
  worker: Accessor<WorkerTask>;
  board?: Accessor<BoardView | undefined>;
  focusTarget?: Accessor<WorkerHistoryFocusTarget | null>;
  onFocusHandled?: () => void;
  onSelect: () => void;
  onRoundsChange?: (rounds: readonly WorkerHistoryRound[]) => void;
  onMessagesChange?: (messages: readonly WorkerHistoryMessage[]) => void;
  /** The worker record's charter, as the history reports it. */
  onBriefChange?: (brief: string | undefined) => void;
  /** Each round entry's actions, drawn inside the entry. */
  roundActions?: (round: WorkerHistoryRound) => JSX.Element;
}) {
  const roundHistory = createHistoryStream(
    mergeWorkerHistoryRounds,
    (row) => row.ordinal,
    (rows) => props.onRoundsChange?.(rows),
  );
  const messageHistory = createHistoryStream(mergeWorkerHistoryMessages, (row) => row.seq);
  const rounds = roundHistory.rows;
  const messages = messageHistory.rows;
  const [loading, setLoading] = createSignal(false);
  const [loadingEarlier, setLoadingEarlier] = createSignal(false);
  const [expandedSummaries, setExpandedSummaries] = createSignal<Record<number, boolean>>({});
  const [highlightedKey, setHighlightedKey] = createSignal<string | null>(null);
  let sectionBodyEl: HTMLElement | undefined;
  let highlightTimer: number | undefined;
  let earlierController: AbortController | null = null;
  const abortEarlier = () => {
    earlierController?.abort();
    earlierController = null;
  };
  onCleanup(() => {
    window.clearTimeout(highlightTimer);
    abortEarlier();
  });

  const projectId = () => props.worker().project_id?.trim() || "";
  const sessionId = () => props.worker().parent_session_id?.trim() || "";
  const workerTarget = () => workerHistorySubject(props.worker());
  const unreadCount = () =>
    boardWorkerForTask(props.board?.(), props.worker())?.unread_message_count ?? 0;

  const refreshKey = createMemo(() => {
    const row = props.worker();
    return [
      projectId(),
      sessionId(),
      workerTarget(),
      row.id,
      row.round ?? 1,
      row.status,
      row.result_disposition ?? "",
      unreadCount(),
    ].join("|");
  });

  let previousTarget = "";
  // Fetch when the request's facts change, not when the roster delivers a new row object.
  const historyRequest = createMemo(() => {
    const pid = projectId();
    const sid = sessionId();
    const target = workerTarget();
    const client = getLycaonClient();
    return pid && sid && target && client ? { key: refreshKey(), pid, sid, target, client } : undefined;
  }, { equals: (a, b) => a?.key === b?.key && a?.client === b?.client });
  createEffect(historyRequest, (request) => {
    if (!request) return;
    const { pid, sid, target, client } = request;
    const switchedWorker = `${pid}|${sid}|${target}` !== previousTarget;
    previousTarget = `${pid}|${sid}|${target}`;
    if (switchedWorker) {
      abortEarlier();
      setLoadingEarlier(false);
      roundHistory.reset();
      props.onBriefChange?.(undefined);
      messageHistory.reset();
      setExpandedSummaries({});
    }
    const controller = new AbortController();
    setLoading(true);
    void client
      .getWorkerHistory(
        pid,
        { sessionId: sid, worker: target, limit: WORKER_HISTORY_PAGE_LIMIT },
        { signal: controller.signal },
      )
      .then((page) => {
        if (controller.signal.aborted) return;
        props.onBriefChange?.(page.brief);
        roundHistory.receive(page.rounds ?? [], page.before_round);
        messageHistory.receive(page.messages ?? [], page.before);
      })
      .catch(() => {
        // Keep previously loaded rows visible when a background refresh fails.
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  });

  createEffect(messages, (rows) => {
    props.onMessagesChange?.(rows);
  });

  const hasMoreEarlier = () => messageHistory.before() !== undefined || roundHistory.before() !== undefined;

  const loadEarlier = async () => {
    const pid = projectId();
    const sid = sessionId();
    const target = workerTarget();
    const client = getLycaonClient();
    const before = messageHistory.before();
    const beforeRound = roundHistory.before();
    if (!pid || !sid || !target || !client || loadingEarlier() || (!before && !beforeRound)) return;
    const controller = new AbortController();
    earlierController = controller;
    setLoadingEarlier(true);
    try {
      // Omitting an exhausted cursor makes the host return newest rows for that
      // stream; discard unrequested stream rows and cursors on response.
      const page = await client.getWorkerHistory(
        pid,
        {
          sessionId: sid,
          worker: target,
          before,
          beforeRound,
          limit: WORKER_HISTORY_PAGE_LIMIT,
        },
        { signal: controller.signal },
      );
      if (controller.signal.aborted) return;
      if (beforeRound) roundHistory.receive(page.rounds ?? [], page.before_round, beforeRound);
      if (before) messageHistory.receive(page.messages ?? [], page.before, before);
    } catch {
      // Keep previously loaded rows and cursors visible so the user can retry.
    } finally {
      if (earlierController === controller) {
        earlierController = null;
      }
      if (!controller.signal.aborted) {
        setLoadingEarlier(false);
      }
    }
  };

  const toggleSummary = (ordinal: number) =>
    setExpandedSummaries((prev) => ({ ...prev, [ordinal]: !prev[ordinal] }));

  createEffect(() => {
    const target = props.focusTarget?.();
    if (target && !loading()) return { target, workerId: props.worker().id };
  }, (request) => {
    if (!request) return;
    const { target, workerId } = request;
    let disposed = false;
    queueMicrotask(() => {
      if (disposed) return;
      const { element: matchEl, key } = resolveHistoryFocusElement(sectionBodyEl, target);
      const revealEl = matchEl ?? document.getElementById(workerHistorySectionId(workerId));
      if (revealEl) {
        if (revealDrawerTranscriptEntry(revealEl) === undefined && typeof revealEl.scrollIntoView === "function") {
          revealEl.scrollIntoView({ block: "nearest" });
        }
      }
      if (key) {
        setHighlightedKey(key);
        window.clearTimeout(highlightTimer);
        highlightTimer = window.setTimeout(() => setHighlightedKey(null), 1400);
      }
      props.onFocusHandled?.();
    });
    return () => { disposed = true; };
  }, { schedule: true });

  const isEmpty = () => rounds().length === 0 && messages().length === 0 && !loading();
  const visible = () => loading() || !isEmpty() || Boolean(props.focusTarget?.());

  return (
    <Show when={visible()}>
      <WorkerTranscriptSection
        title="History"
        sectionKey="history"
        id={workerHistorySectionId(props.worker().id)}
        class="den-worker-transcript-history"
        data-testid="worker-history-section"
        status={loading() ? "working" : "complete"}
        busy={loading() || loadingEarlier()}
        bodyRef={(el) => {
          sectionBodyEl = el;
        }}
        onSelect={props.onSelect}
      >
      <Show when={hasMoreEarlier()}>
        <button
          type="button"
          class="den-worker-history-action"
          data-testid="worker-history-load-more"
          disabled={loadingEarlier()}
          onClick={() => void loadEarlier()}
        >
          {loadingEarlier() ? "Loading earlier…" : "Load earlier"}
        </button>
      </Show>
      <Show
        when={!isEmpty()}
        fallback={<p class="den-worker-transcript-empty den-worker-transcript-empty--inline">No rounds or messages recorded yet.</p>}
      >
        <Show when={messages().length > 0}>
          <section class="den-worker-history-group">
            <h4 class="den-worker-transcript-coordination-heading">Messages and instructions</h4>
            <ul class="den-worker-history-list">
              <For each={messages()}>
                {(msg) => (
                  <li
                    class={["den-worker-history-item", { "den-worker-history-item--highlight": highlightedKey() === `msg:${msg.seq}` }]}
                    data-testid="worker-history-message"
                    data-message-seq={msg.seq}
                    data-sender-role={msg.sender_role}
                    data-instruction-status={msg.instruction_status}
                    data-needs-reply={msg.needs_reply ? "true" : undefined}
                  >
                    <div class="den-worker-history-meta">
                      <span class="den-worker-history-sender">{workerHistorySenderLabel(msg.sender_role)}</span>
                      <Show when={(msg.round_ordinal ?? 0) > 0}>
                        <span class="den-worker-fact-badge">Round {msg.round_ordinal}</span>
                      </Show>
                      <Show when={msg.instruction_status} keyed>
                        {(status) => (
                          <span class="den-worker-fact-badge" data-testid="worker-instruction-status">
                            {workerInstructionStatusLabel(status)}
                          </span>
                        )}
                      </Show>
                      <Show when={msg.needs_reply}>
                        <span class="den-worker-fact-badge">Needs reply</span>
                      </Show>
                      <Show when={msg.sender_role === WORKER_MESSAGE_SENDER_ROLE.WORKER && !msg.delivered}>
                        <span class="den-worker-fact-badge">Unread</span>
                      </Show>
                    </div>
                    <p class="den-worker-history-body">{msg.body}</p>
                  </li>
                )}
              </For>
            </ul>
          </section>
        </Show>
        <Show when={rounds().length > 0}>
          <section class="den-worker-history-group">
            <h4 class="den-worker-transcript-coordination-heading">Rounds</h4>
            <ul class="den-worker-history-list">
              <For each={rounds()}>
                {(round) => {
                  const disp = () => workerRoundDisposition(round);
                  const canToggleEarlier = () =>
                    Boolean(round.result_handle && round.result_handle !== props.worker().result_handle);
                  const summaryText = () =>
                    round.result?.summary?.trim() || round.failure?.message?.trim() || "";
                  return (
                    <li
                      class={["den-worker-history-item", { "den-worker-history-item--highlight": highlightedKey() === `round:${round.worker_id}` }]}
                      data-testid="worker-history-round"
                      data-round-job-id={round.worker_id}
                    >
                      <div class="den-worker-history-meta">
                        <span class="den-worker-history-sender">Round {round.ordinal}</span>
                        <Show when={round.status}>
                          {(st) => <span class="den-worker-fact-badge">{formatSentenceCase(st())}</span>}
                        </Show>
                        <Show when={disp()} keyed>
                          {(d) => (
                            <span
                              class="den-worker-fact-badge"
                              data-testid="worker-round-disposition"
                              data-disposition={d.disposition}
                            >
                              {d.label}
                            </span>
                          )}
                        </Show>
                        <Show when={canToggleEarlier()}>
                          <button
                            type="button"
                            class="den-worker-history-action"
                            data-testid={`worker-round-summary-toggle-${round.ordinal}`}
                            aria-expanded={Boolean(expandedSummaries()[round.ordinal]) ? "true" : "false"}
                            onClick={() => toggleSummary(round.ordinal)}
                          >
                            {expandedSummaries()[round.ordinal] ? "Hide summary" : "Show summary"}
                          </button>
                        </Show>
                      </div>
                      <Show when={round.review_of}>
                        {(reviewHandle) => (
                          <p class="den-worker-reviewed-subject" data-testid="worker-round-reviewed-subject">
                            Reviewed result · <code>{reviewHandle()}</code>
                          </p>
                        )}
                      </Show>
                      <Show when={summaryText()}>
                        {(text) => <p class="den-worker-history-body">{text()}</p>}
                      </Show>
                      <Show when={canToggleEarlier() && expandedSummaries()[round.ordinal]}>
                        <WorkerSummarySection
                          inline
                          resultHandle={() => round.result_handle}
                          projectId={() => projectId() || undefined}
                        />
                      </Show>
                      {props.roundActions?.(round)}
                    </li>
                  );
                }}
              </For>
            </ul>
          </section>
        </Show>
      </Show>
      </WorkerTranscriptSection>
    </Show>
  );
}
