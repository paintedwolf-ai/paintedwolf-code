import { For, Show, createEffect, createMemo, createSignal, onCleanup, untrack, type Accessor } from "solid-js";
import type { FindingsDigest, Message, WorkerHistoryMessage, WorkerHistoryRound, WorkerSummaryMeta, WorkerTask } from "../../api/types.ts";
import { workerRoundJoin, type WorkerRoundJoin } from "../../chat/worker/worker-round-join.ts";
import type { ResolveProjectRoot } from "../../api/project-path.ts";
import {
  workerRoundHasEvidence,
  workerEvidenceSectionId,
} from "../../chat/worker/worker-evidence-model.ts";
import {
  findSessionWorker,
  workerJobRef,
  workerDispatchParamRows,
  workerRowStatus,
  type WorkerDrawerFocus,
} from "../../chat/worker/workers-model.ts";
import { liveGeneratingTokensFromMessages } from "../../chat/transcript/projection/generating-tokens.ts";
import { workerTranscriptRowsForDisplay } from "../../chat/worker/worker-transcript-coalesce.ts";
import {
  ensureWorkerTranscriptRevealAnchorLoaded,
  loadWorkerTranscriptPage,
  watchWorkerTranscriptLoadMore,
} from "../../chat/worker/worker-transcript-load-more.ts";
import { createWorkerJobWorkspace } from "../../chat/worker/worker-job-workspace.ts";
import { workerTranscriptKey } from "../../chat/worker/worker-transcript.ts";
import type { TranscriptPageEdge } from "../../chat/transcript/layout/transcript-window.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { scrollportMotionContaining } from "../../platform/scrolling/scrollport-motion.ts";
import { DEN_SCROLLPORT_VIEWPORT_CLASS } from "../../platform/scrolling/scrollport-frame-dom.ts";
import { scheduleScrollportFrame } from "../../platform/scrolling/scrollport-frame.ts";
import { observeSharedContentBox } from "../../layout/shared-resize-observer.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { valueOf } from "../../store/load-state.ts";
import { ChatDestinationScope, chatDestinationOf } from "../../chat/composer/chat-destination-scope.tsx";
import {
  createTranscriptViewportController,
  TranscriptViewportProvider,
} from "../../chat/stream/transcript-viewport.tsx";
import { bindFindableView } from "../../find/use-findable-view.ts";
import { MarkdownBody } from "../transcript/MarkdownBody.tsx";
import { SessionTranscript } from "../transcript/SessionTranscript.tsx";
import { WorkerCoordinationSection } from "./WorkerCoordinationSection.tsx";
import { WorkerEvidenceSection } from "./WorkerEvidenceSection.tsx";
import {
  WorkerHistorySection,
  type WorkerHistoryFocusTarget,
} from "./WorkerHistorySection.tsx";
import {
  WorkerTranscriptSection,
  type WorkerSectionKey,
} from "./WorkerTranscriptSection.tsx";
import { WorkerSummarySection } from "./WorkerSummarySection.tsx";
import { WorkerRoundEntryActions } from "./WorkerRoundEntryActions.tsx";
import { WorkerWorkingIndicator } from "./WorkerWorkingIndicator.tsx";
import {
  pinDrawerTranscriptSection,
  revealDrawerTranscriptEntry,
} from "../../shell/drawer-transcript-scroll.ts";

type Props = {
  workerId: string | null;
  workers: readonly WorkerTask[];
  appStore: AppStore;
  projectDir: string;
  rootRefs?: readonly ResolveProjectRoot[];
  emptyLabel?: string;
  scrollToFocus?: WorkerDrawerFocus;
  onScrollToFocusHandled?: () => void;
};

type WorkerTranscriptPaneProps = {
  worker: Accessor<WorkerTask>;
  appStore: AppStore;
  projectDir: string;
  rootRefs?: readonly ResolveProjectRoot[];
  setPaneEl: (el: HTMLDivElement) => void;
  dispatchPrompt: Accessor<string>;
  dispatchParams: Accessor<ReturnType<typeof workerDispatchParamRows>>;
  displayMessages: Accessor<Message[]>;
  isWorking: Accessor<boolean>;
  generatingTokens: Accessor<number>;
  findingsDigest: Accessor<FindingsDigest | undefined>;
  selectedJobId: Accessor<string>;
  onRoundsChange: (rounds: readonly WorkerHistoryRound[]) => void;
  onHistoryMessagesChange: (messages: readonly WorkerHistoryMessage[]) => void;
  onBriefChange: (brief: string | undefined) => void;
  roundJoin: Accessor<WorkerRoundJoin | undefined>;
  summaryMeta: Accessor<WorkerSummaryMeta | undefined>;
  onOpenEvidence: (round: WorkerHistoryRound) => void;
  evidenceHighlight: Accessor<boolean>;
  historyFocus: Accessor<WorkerHistoryFocusTarget | null>;
  onHistoryFocusHandled?: () => void;
  activityPreview: Accessor<string | null>;
  selectSection: (key: WorkerSectionKey) => void;
};

function WorkerTranscriptPane(props: WorkerTranscriptPaneProps) {
  const transcriptKey = () => workerTranscriptKey(props.worker());
  createEffect(transcriptKey, (key) => (key ? props.appStore.actions.retainWorkerTranscript(key) : undefined));
  const [paneRoot, setPaneRoot] = createSignal<HTMLDivElement | null>(null);
  const [activityBody, setActivityBody] = createSignal<HTMLElement>();
  const [loadingEdge, setLoadingEdge] = createSignal<TranscriptPageEdge>();
  const childSessionId = () => props.worker().child_session_id?.trim() ?? "";
  const transcriptViewport = createTranscriptViewportController({
    sessionId: childSessionId,
    followTail: false,
  });
  createEffect(paneRoot, (pane) => {
    const streamEl = pane
      ? (scrollportMotionContaining(pane)?.viewport ??
        pane.closest<HTMLElement>(`.${DEN_SCROLLPORT_VIEWPORT_CLASS}`) ??
        pane)
      : null;
    transcriptViewport.attachStream(streamEl);
    return () => transcriptViewport.attachStream(null);
  });
  bindFindableView({
    id: "worker-transcript",
    root: paneRoot,
  });
  const resident = () => {
    const key = transcriptKey();
    return key ? props.appStore.state.workerTranscripts[key]?.window : undefined;
  };
  // Rows wait for the first page when the reader meets the activity from above.
  const activityRows = () => (loadingEdge() === "start" ? [] : props.displayMessages());
  // Across a tail gap the rows end before the live tail, so nothing below them is current.
  const showsLiveEnd = () => !resident()?.hasTailGap;
  const jobWorkspace = createWorkerJobWorkspace(
    getLycaonClient,
    () => props.worker().child_session_id?.trim() || props.worker().parent_session_id?.trim() || "",
    () => props.worker().id,
  );
  const [requestPagingCheck, setRequestPagingCheck] = createSignal<() => void>();
  createEffect(() => ({ body: activityBody(), pane: paneRoot() }), ({ body, pane }) => {
    const viewport = pane
      ? (scrollportMotionContaining(pane)?.viewport ?? pane.closest<HTMLElement>(`.${DEN_SCROLLPORT_VIEWPORT_CLASS}`) ?? undefined)
      : undefined;
    if (!body || !pane || !viewport) return;
    const watcher = watchWorkerTranscriptLoadMore({
      viewport,
      activity: activityBody,
      resident,
      load: (edge) => {
        const client = getLycaonClient();
        return client
          ? loadWorkerTranscriptPage(client, props.appStore, untrack(props.worker), edge)
          : Promise.resolve(false);
      },
      onLoading: setLoadingEdge,
    });
    // The last section sizes itself to the reading area so it can scroll into its slot.
    const stopSizing = observeSharedContentBox(viewport, () => {
      pane.style.setProperty("--worker-reading-h", `${viewport.clientHeight}px`);
    });
    const requestCheck = () => scheduleScrollportFrame(viewport, "observe", watcher.check);
    setRequestPagingCheck(() => requestCheck);
    return () => {
      setRequestPagingCheck(undefined);
      stopSizing();
      watcher.stop();
    };
  }, { schedule: true });
  // New rows can bring an edge into reach without a scroll.
  createEffect(() => [requestPagingCheck(), resident()] as const, ([check]) => {
    check?.();
  });
  return (
    <div
      class="den-worker-transcript-pane"
      ref={(el) => {
        setPaneRoot(el);
        props.setPaneEl(el);
      }}
    >
      <WorkerSummarySection worker={props.worker} onSelect={() => props.selectSection("summary")} />
      <Show when={props.dispatchPrompt()}>
        <WorkerTranscriptSection
          title="Task"
          sectionKey="task"
          class="den-worker-transcript-task"
          data-testid="worker-dispatch"
          status="complete"
          onSelect={() => props.selectSection("task")}
        >
          <MarkdownBody
            source={props.dispatchPrompt()}
            literalHtml
            class="assistant-prose"
            projectId={props.worker().project_id?.trim() || undefined}
          />
          <Show when={props.dispatchParams().length > 0}>
            <dl class="den-worker-transcript-params">
              <For each={props.dispatchParams()}>
                {(param) => (
                  <>
                    <dt>{param.label}</dt>
                    <dd>{param.value}</dd>
                  </>
                )}
              </For>
            </dl>
          </Show>
        </WorkerTranscriptSection>
      </Show>
      <WorkerHistorySection
        worker={props.worker}
        board={() => props.appStore.state.board}
        focusTarget={props.historyFocus}
        onFocusHandled={props.onHistoryFocusHandled}
        onSelect={() => props.selectSection("history")}
        onRoundsChange={props.onRoundsChange}
        onMessagesChange={props.onHistoryMessagesChange}
        onBriefChange={props.onBriefChange}
        roundActions={(round) => (
          <WorkerRoundEntryActions
            worker={props.worker()}
            round={round}
            hasEvidence={workerRoundHasEvidence(props.worker(), round)}
            onOpenEvidence={props.onOpenEvidence}
            rootRefs={props.rootRefs}
            chatDestination={chatDestinationOf(props.worker().project_id, props.worker().parent_session_id)}
          />
        )}
      />
      <WorkerTranscriptSection
        title="Activity"
        sectionKey="activity"
        class="den-worker-transcript-activity"
        data-testid="worker-activity"
        status={props.isWorking() ? "working" : "complete"}
        onSelect={() => props.selectSection("activity")}
        bodyRef={setActivityBody}
        busy={loadingEdge() !== undefined}
      >
        <Show when={activityRows().length > 0}>
          <TranscriptViewportProvider value={transcriptViewport}>
            <SessionTranscript
              messages={activityRows()}
              layout="worker"
              sessionId={props.worker().child_session_id?.trim() || null}
              projectId={props.worker().project_id?.trim() || undefined}
              branchJobId={props.worker().id}
              branchWorkspace={jobWorkspace()}
              checkpointClient={getLycaonClient()}
              checkpointAppStore={props.appStore}
              projectDir={props.projectDir}
              activeRootId={props.worker().workspace_root_id?.trim() || undefined}
              workerRounds={props.roundJoin()}
              ensureWorkerAnchorLoaded={async (anchor) => {
                const client = getLycaonClient();
                if (!client) return;
                await ensureWorkerTranscriptRevealAnchorLoaded(
                  client,
                  props.appStore,
                  untrack(props.worker),
                  anchor,
                );
              }}
            />
          </TranscriptViewportProvider>
        </Show>
        <Show
          when={
            props.displayMessages().length === 0 &&
            !props.isWorking() &&
            !props.activityPreview()
          }
        >
          <p class="den-worker-transcript-empty den-worker-transcript-empty--inline" data-testid="worker-no-activity">
            No activity yet for this worker.
          </p>
        </Show>
        <Show when={activityRows().length === 0 && props.activityPreview()}>
          {(line) => (
            <p
              class="den-worker-transcript-activity-preview"
              data-testid="worker-activity-preview"
            >
              {line()}
            </p>
          )}
        </Show>
        <Show when={props.isWorking() && showsLiveEnd()}>
          <WorkerWorkingIndicator generatingTokens={props.generatingTokens()} />
        </Show>
      </WorkerTranscriptSection>
      <WorkerCoordinationSection
        worker={props.worker()}
        findings={props.findingsDigest()}
        board={props.appStore.state.board}
        workers={props.appStore.state.workers}
        onSelect={() => props.selectSection("coordination")}
      />
      <WorkerEvidenceSection
        worker={props.worker()}
        jobId={props.selectedJobId()}
        summaryMeta={props.summaryMeta()}
        highlight={props.evidenceHighlight()}
        onSelect={() => props.selectSection("evidence")}
      />
    </div>
  );
}

/** Renders cached rows; the drawer hydrates them. */
export function WorkerTranscript(props: Props) {
  const [highlightedWorkerId, setHighlightedWorkerId] = createSignal<string>();
  const evidenceHighlight = () => {
    const id = highlightedWorkerId();
    return id !== undefined && (id === selectedJobId() || id === props.workerId?.trim());
  };
  let evidenceHighlightTimer: number | undefined;
  onCleanup(() => window.clearTimeout(evidenceHighlightTimer));
  let paneEl: HTMLDivElement | undefined;

  const [rounds, setRounds] = createSignal<readonly WorkerHistoryRound[]>([]);
  const [selectedRoundOrdinal, setSelectedRoundOrdinal] = createSignal<number | undefined>();
  const [historyMessages, setHistoryMessages] = createSignal<readonly WorkerHistoryMessage[]>([]);
  const [brief, setBrief] = createSignal<string | undefined>();

  const worker = createMemo(() => {
    const id = props.workerId?.trim();
    if (!id) return null;
    return findSessionWorker(props.workers, workerJobRef(id), props.appStore.state.workers) ?? null;
  });

  // A refreshed roster row is the same job; only another job starts History over.
  const workerJobId = createMemo(() => worker()?.id);
  createEffect(workerJobId, () => {
    setRounds([]);
    setHistoryMessages([]);
    setBrief(undefined);
    setSelectedRoundOrdinal(undefined);
  });

  const roundJoin = createMemo(() =>
    worker() ? workerRoundJoin({ rounds: rounds(), messages: historyMessages() }) : undefined,
  );

  const selectedRound = createMemo<WorkerHistoryRound | undefined>(() => {
    const list = rounds();
    if (list.length === 0) return undefined;
    const picked = selectedRoundOrdinal();
    if (picked !== undefined) {
      const exact = list.find((r) => r.ordinal === picked);
      if (exact) return exact;
    }
    return list[list.length - 1];
  });

  const selectedJobId = createMemo(
    () => selectedRound()?.worker_id?.trim() || worker()?.id?.trim() || "",
  );

  const summaryMeta = createMemo(() => selectedRound()?.worker_summary);

  const displayMessages = createMemo(() => {
    const row = worker();
    const key = row ? workerTranscriptKey(row) : undefined;
    if (!key) return [];
    const cached = workerTranscriptRowsForDisplay(props.appStore, key);
    return cached ? [...cached] : [];
  });

  const activityPreview = createMemo(() => {
    const row = worker();
    if (!row) return null;
    const used = row.tool_loops_used ?? 0;
    if (used <= 0) return null;
    return `${used} ${used === 1 ? "turn" : "turns"} so far`;
  });

  const isWorking = createMemo(() => {
    const row = worker();
    if (!row) return false;
    return workerRowStatus(row) === "running";
  });

  const generatingTokens = createMemo(() =>
    liveGeneratingTokensFromMessages(displayMessages()),
  );

  // Task is the worker's standing brief; each round's own brief is its assignment.
  const dispatchPrompt = createMemo(() => brief()?.trim() ?? "");

  const dispatchParams = createMemo(() => {
    const row = worker();
    if (!row) return [];
    return workerDispatchParamRows(row, props.appStore.state.messages);
  });

  const findingsDigest = createMemo(
    () => valueOf(props.appStore.state.findings) ?? undefined,
  );

  const historyFocus = createMemo<WorkerHistoryFocusTarget | null>(() => {
    const focus = props.scrollToFocus;
    if (focus && typeof focus === "object" && focus.section === "history") {
      return { messageSeq: focus.messageSeq, roundJobId: focus.roundJobId };
    }
    return null;
  });

  // Section bodies align below the sticky headers.
  const selectSection = (key: WorkerSectionKey) => {
    void pinDrawerTranscriptSection(paneEl, key);
  };

  /** Reveals a job's Evidence entry once it renders, then calls `done` either way. */
  const revealEvidence = (jobId: string, done?: () => void) => {
    let pendingFrame: number | undefined;
    let disposed = false;
    const attempt = (attemptsLeft: number) => {
      if (disposed) return;
      const el = document.getElementById(workerEvidenceSectionId(jobId));
      if (el) {
        void revealDrawerTranscriptEntry(el);
        setHighlightedWorkerId(jobId);
        window.clearTimeout(evidenceHighlightTimer);
        evidenceHighlightTimer = window.setTimeout(() => setHighlightedWorkerId(undefined), 1200);
        done?.();
        return;
      }
      if (attemptsLeft > 0) {
        pendingFrame = requestAnimationFrame(() => attempt(attemptsLeft - 1));
        return;
      }
      done?.();
    };
    queueMicrotask(() => attempt(8));
    return () => {
      disposed = true;
      if (pendingFrame !== undefined) cancelAnimationFrame(pendingFrame);
    };
  };

  let cancelEvidenceReveal: (() => void) | undefined;
  onCleanup(() => cancelEvidenceReveal?.());
  // The Evidence section follows the round whose entry asked for it.
  const openRoundEvidence = (round: WorkerHistoryRound) => {
    const id = round.worker_id.trim();
    if (!id) return;
    setSelectedRoundOrdinal(round.ordinal);
    cancelEvidenceReveal?.();
    cancelEvidenceReveal = revealEvidence(id);
  };

  createEffect(() => props.scrollToFocus === "evidence" ? (selectedJobId() || props.workerId?.trim()) : undefined, (id) => {
    if (!id) return;
    return revealEvidence(id, () => props.onScrollToFocusHandled?.());
  }, { schedule: true });

  createEffect(() => props.workerId?.trim(), (id) => {
    if (!id || untrack(() => props.scrollToFocus) != null) return;
    let disposed = false;
    queueMicrotask(() => {
      if (disposed || !paneEl?.isConnected) return;
      const motion = scrollportMotionContaining(paneEl);
      motion?.cancelApplicationMotion();
      motion?.commit(0, "jump");
    });
    return () => { disposed = true; };
  }, { schedule: true });

  return (
    <Show
      when={props.workerId?.trim()}
      keyed
      fallback={
        <p class="den-worker-transcript-empty">
          {props.emptyLabel ?? "Select a worker to view activity."}
        </p>
      }
    >
      {(_workerId) => (
        <Show
          when={worker()}
          fallback={
            <p class="den-worker-transcript-empty">
              {props.emptyLabel ?? "Select a worker to view activity."}
            </p>
          }
        >
          <ChatDestinationScope
            destination={chatDestinationOf(worker()?.project_id, worker()?.parent_session_id)}
          >
            <WorkerTranscriptPane
              worker={worker as Accessor<WorkerTask>}
              appStore={props.appStore}
              projectDir={props.projectDir}
              rootRefs={props.rootRefs}
              setPaneEl={(el) => {
                paneEl = el;
              }}
              dispatchPrompt={dispatchPrompt}
              dispatchParams={dispatchParams}
              displayMessages={displayMessages}
              isWorking={isWorking}
              generatingTokens={generatingTokens}
              activityPreview={activityPreview}
              findingsDigest={findingsDigest}
              selectedJobId={selectedJobId}
              onRoundsChange={setRounds}
              onHistoryMessagesChange={setHistoryMessages}
              onBriefChange={setBrief}
              roundJoin={roundJoin}
              summaryMeta={summaryMeta}
              onOpenEvidence={openRoundEvidence}
              evidenceHighlight={evidenceHighlight}
              historyFocus={historyFocus}
              onHistoryFocusHandled={props.onScrollToFocusHandled}
              selectSection={selectSection}
            />
          </ChatDestinationScope>
        </Show>
      )}
    </Show>
  );
}
