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
  workerMessageReadStateLabel,
  workerReplyStateLabel,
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

export type { WorkerHistoryFocusTarget };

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
  const [rounds, setRounds] = createSignal<WorkerHistoryRound[]>([]);
  const [messages, setMessages] = createSignal<WorkerHistoryMessage[]>([]);
  const [before, setBefore] = createSignal<number | undefined>();
  const [beforeRound, setBeforeRound] = createSignal<number | undefined>();
  const [loading, setLoading] = createSignal(false);
  const [loadingEarlier, setLoadingEarlier] = createSignal(false);
  const [expandedSummaries, setExpandedSummaries] = createSignal<Record<number, boolean>>({});
  const [highlightedKey, setHighlightedKey] = createSignal<string | null>(null);
  let sectionBodyEl: HTMLElement | undefined;
  let highlightTimer: number | undefined;
  onCleanup(() => window.clearTimeout(highlightTimer));

  const projectId = () => props.worker().project_id?.trim() || "";
  const sessionId = () => props.worker().parent_session_id?.trim() || "";
  const workerTarget = () => workerHistorySubject(props.worker());
  const boardWorker = () => boardWorkerForTask(props.board?.(), props.worker());
  const unreadCount = () => boardWorker()?.unread_message_count ?? 0;
  const repliesWaiting = () => boardWorker()?.replies_waiting ?? 0;
  const messageHistoryRevision = () => boardWorker()?.message_history_revision ?? 0;

  // Each request tracks its own error independently so loading earlier pages
  // never hides a failed newest-page refresh, and vice versa.
  const [latestFailed, setLatestFailed] = createSignal(false);
  const [earlierFailed, setEarlierFailed] = createSignal(false);
  const [retries, setRetries] = createSignal(0);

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
      repliesWaiting(),
      messageHistoryRevision(),
      retries(),
    ].join("|");
  });

  let appliedTarget = "";
  let appliedRevision: number | undefined;
  let appliedRounds = false;
  let historyGeneration = 0;
  let earlierRequestSeq = 0;
  // Fetch when the request's facts change, not when the roster delivers a new row object.
  const historyRequest = createMemo(() => {
    const pid = projectId();
    const sid = sessionId();
    const target = workerTarget();
    const client = getLycaonClient();
    const revision = messageHistoryRevision();
    return pid && sid && target && client ? { key: refreshKey(), pid, sid, target, revision, client } : undefined;
  }, { equals: (a, b) => a?.key === b?.key && a?.client === b?.client });
  createEffect(historyRequest, (request) => {
    if (!request) return;
    const { pid, sid, target, revision, client } = request;
    const targetKey = `${pid}|${sid}|${target}`;
    const switchedWorker = targetKey !== appliedTarget;
    if (switchedWorker) {
      appliedTarget = targetKey;
      appliedRevision = undefined;
      appliedRounds = false;
      historyGeneration += 1;
      earlierRequestSeq += 1;
      setLoadingEarlier(false);
      setLatestFailed(false);
      setEarlierFailed(false);
      setRounds([]);
      props.onRoundsChange?.([]);
      props.onBriefChange?.(undefined);
      setMessages([]);
      setBefore(undefined);
      setBeforeRound(undefined);
      setExpandedSummaries({});
    }
    const controller = new AbortController();
    setLatestFailed(false);
    setLoading(true);
    void client
      .getWorkerHistory(
        pid,
        { sessionId: sid, worker: target, limit: WORKER_HISTORY_PAGE_LIMIT },
        { signal: controller.signal },
      )
      .then((page) => {
        if (controller.signal.aborted || targetKey !== appliedTarget) return;
        const resetMessages = appliedRevision === undefined || revision !== appliedRevision;
        const resetRounds = !appliedRounds;
        if (resetMessages) {
          historyGeneration += 1;
          earlierRequestSeq += 1;
          setLoadingEarlier(false);
          setEarlierFailed(false);
        }
        appliedRevision = revision;
        appliedRounds = true;
        props.onBriefChange?.(page.brief);
        setRounds((prev) => {
          const next = mergeWorkerHistoryRounds(resetRounds ? [] : prev, page.rounds ?? []);
          props.onRoundsChange?.(next);
          return next;
        });
        setMessages((prev) =>
          mergeWorkerHistoryMessages(resetMessages ? [] : prev, page.messages ?? []),
        );
        if (resetMessages) {
          setBefore(page.before);
        }
        if (resetRounds) {
          setBeforeRound(page.before_round);
        }
      })
      .catch(() => {
        if (!controller.signal.aborted && targetKey === appliedTarget) setLatestFailed(true);
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  });

  createEffect(messages, (rows) => {
    props.onMessagesChange?.(rows);
  });

  const hasMoreEarlier = () => (before() ?? 0) > 0 || (beforeRound() ?? 0) > 0;

  const loadEarlier = async () => {
    const pid = projectId();
    const sid = sessionId();
    const target = workerTarget();
    const client = getLycaonClient();
    if (!pid || !sid || !target || !client || loadingEarlier() || !hasMoreEarlier()) return;
    const reqTarget = `${pid}|${sid}|${target}`;
    const reqGeneration = historyGeneration;
    const reqSeq = ++earlierRequestSeq;
    const reqBefore = (before() ?? 0) > 0 ? before() : undefined;
    const reqBeforeRound = (beforeRound() ?? 0) > 0 ? beforeRound() : undefined;
    setEarlierFailed(false);
    setLoadingEarlier(true);
    try {
      const page = await client.getWorkerHistory(pid, {
        sessionId: sid,
        worker: target,
        before: reqBefore,
        beforeRound: reqBeforeRound,
        limit: WORKER_HISTORY_PAGE_LIMIT,
      });
      if (reqGeneration !== historyGeneration || reqTarget !== appliedTarget) return;
      if (reqBeforeRound !== undefined) {
        setRounds((prev) => {
          const next = mergeWorkerHistoryRounds(prev, page.rounds ?? []);
          props.onRoundsChange?.(next);
          return next;
        });
        setBeforeRound(page.before_round);
      }
      if (reqBefore !== undefined) {
        setMessages((prev) => mergeWorkerHistoryMessages(prev, page.messages ?? []));
        setBefore(page.before);
      }
    } catch {
      if (reqSeq === earlierRequestSeq) setEarlierFailed(true);
    } finally {
      if (reqSeq === earlierRequestSeq) setLoadingEarlier(false);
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
  const visible = () => loading() || latestFailed() || earlierFailed() || !isEmpty() || Boolean(props.focusTarget?.());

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
      <Show when={latestFailed()}>
        <p class="den-worker-transcript-empty den-worker-transcript-empty--inline" role="alert" data-testid="worker-history-load-failed">
          The history could not be loaded.
        </p>
        <button type="button" class="den-worker-history-action" onClick={() => setRetries((n) => n + 1)}>
          Try again
        </button>
      </Show>
      <Show when={earlierFailed()}>
        <p class="den-worker-transcript-empty den-worker-transcript-empty--inline" role="alert" data-testid="worker-history-earlier-load-failed">
          Earlier history could not be loaded.
        </p>
      </Show>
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
        fallback={
          <Show when={!latestFailed()}>
            <p class="den-worker-transcript-empty den-worker-transcript-empty--inline">No rounds or messages recorded yet.</p>
          </Show>
        }
      >
        <Show when={messages().length > 0}>
          <section class="den-worker-history-group">
            <h4 class="den-worker-transcript-coordination-heading">Messages and instructions</h4>
            <ul class="den-worker-history-list">
              <For each={messages()}>
                {(msg) => {
                  const readLabel = () => workerMessageReadStateLabel(msg.read_state);
                  const replyLabel = () =>
                    msg.reply_state ? workerReplyStateLabel(msg.reply_state) : undefined;
                  return (
                    <li
                      class={["den-worker-history-item", { "den-worker-history-item--highlight": highlightedKey() === `msg:${msg.seq}` }]}
                      data-testid="worker-history-message"
                      data-message-seq={msg.seq}
                      data-sender-role={msg.sender_role}
                      data-read-state={msg.read_state}
                      data-needs-reply={msg.needs_reply ? "true" : undefined}
                      data-reply-state={msg.reply_state}
                    >
                      <div class="den-worker-history-meta">
                        <span class="den-worker-history-sender">{workerHistorySenderLabel(msg.sender_role)}</span>
                        <Show when={(msg.round_ordinal ?? 0) > 0}>
                          <span class="den-worker-fact-badge">Round {msg.round_ordinal}</span>
                        </Show>
                        <span
                          class="den-worker-fact-badge"
                          data-testid="worker-message-read-state"
                          data-read-state={msg.read_state}
                        >
                          {readLabel()}
                        </span>
                        <Show when={replyLabel()} keyed>
                          {(label) => (
                            <span
                              class="den-worker-fact-badge"
                              data-testid="worker-message-reply-state"
                              data-reply-state={msg.reply_state}
                            >
                              {label}
                            </span>
                          )}
                        </Show>
                      </div>
                      <p class="den-worker-history-body">{msg.body}</p>
                    </li>
                  );
                }}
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
                      <Show when={round.result?.change_report?.changes_in_workspace}>
                        <p class="den-worker-history-body" data-testid="worker-round-changes-in-workspace">
                          Its changes could not be saved with its result. They are still in its workspace.
                        </p>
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
