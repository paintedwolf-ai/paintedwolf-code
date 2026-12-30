import { indexTranscriptToolCallRows, updateTranscriptToolCallRows } from "../chat/session/transcript-tool-call-rows.ts";
import { notifyWorkerRoundCompleted } from "../files/source/worker-workspaces.ts";
import {
  applyBootstrapContinuations,
  applyContinuationNotice,
} from "../notices/continuation-notices.ts";
import { mergeSessionMode, replaceSessionWithMode, sessionReceivesMode } from "../chat/session/session-mode-projection.ts";
import { settleSessionModeIntent } from "../chat/session/session-mode-state.ts";
import { $PROXY, createStore, getObserver, runWithOwner, type StoreSetter } from "solid-js";
import { applySessionSnapshotToDraft } from "./app-state-helpers.ts";
import { projectMatchesDir } from "../api/project-path.ts";
import { isEnterableSessionStatus } from "../api/session-status.generated.ts";
import { replayBufferedChildMessageEvents } from "../chat/transcript/projection/worker-child-message-buffer.ts";
import { replayForegroundBufferedMessages } from "../chat/transcript/projection/message-events.ts";
import type { CodeScanEvent, Message, Project, QueueDraft, WorkerTask } from "../api/types.ts";
import { dropWorkerTranscripts, workerTranscriptKey, WorkerTranscriptRetention } from "../chat/worker/worker-transcript.ts";
import { loadFailed, loaded, unloaded, valueOf } from "./load-state.ts";
import { reconcilePendingOnQueueDraft } from "../chat/send/pending-sends.ts";
import { pendingFromEvent } from "../chat/checkpoint/checkpoint-model.ts";
import {
  clearTranscriptEntryMemory,
  markTranscriptLiveEntries,
  markTranscriptSessionHydrated,
  transcriptEntryKeysFromMessages,
} from "../chat/transcript/presentation/transcript-entry.ts";
import { clearVisualArtifactSessionMemory, noteVisualArtifactIntroBaseline } from "../chat/visual/visual-artifact-reveal.ts";
import { mergeTranscriptBaseline } from "../chat/transcript/projection/transcript-baseline-merge.ts";
import {
  releaseAdmittedTranscriptReach,
  transcriptReaderReach,
} from "../chat/transcript/history/transcript-reader-reach.ts";
import { TranscriptObservedRevisions } from "../chat/transcript/layout/transcript-observed-revisions.ts";
import { traceTranscriptPageEvictions } from "../chat/transcript/layout/transcript-paging-trace.ts";
import { TRANSCRIPT_RESIDENT_ORD_BUDGET, appendToTail, applyTranscriptPage, copyTranscriptWindow, emptyTranscriptWindow, installTailWindow, materializeTranscriptWindow, mergeIntoTail, patchRowInWindow, precedesLiveTail, refreshTailWindow, resetOlderPages, residentPageOrds, transcriptWindowPage, trimOldestPages, type TranscriptEvictedPage } from "../chat/transcript/layout/transcript-window.ts";
import { clearDraftVersionCache } from "../chat/draft/draft-version-cache.ts";
import { clearChatContentCache } from "../chat/transcript/content/chat-content-reader.ts";
import { messagesEqual } from "../chat/transcript/projection/messages-equal.ts";
import { mergeTurnClocks } from "../chat/session/turn-clock.ts";
import { mergeTurnLoads } from "../chat/session/turn-load.ts";
import { latestMessageSnapshot, messageLiveFieldsEqual } from "../chat/transcript/projection/messages-equal.ts";
import { mergedWorkerProgressFromEvent, reconcileSessionWorkersFromList, workerStoreFingerprint, workerTasksSliceEqual, workersForSession } from "../chat/worker/workers-model.ts";
import {
  createLlmCallOrderTracker,
  createSessionActivityActions,
  createSessionActivityTracker,
  mutateSessionActivity,
  reconcileBootstrapLlmCall,
} from "./session-activity-actions.ts";
import { createSessionCoordinationActions } from "./session-coordination-actions.ts";
import { createGitCacheActions } from "./git-cache-actions.ts";
import { type AppState, type AppStoreActions, type AppStore, type CodeScanSubscription } from "./app-state-model.ts";
import { isWorkerStatusTerminal } from "../api/vocab-groups.generated.ts";
import { MESSAGE_ROLE, SESSION_STATUS, WORKER_STATUS } from "../api/vocab.generated.ts";

export const INITIAL_APP_STATE: Readonly<AppState> = {
  messages: [],
  transcriptToolCallRows: {},
  transcript: emptyTranscriptWindow(),
  transcriptWatermark: 0,
  turnClocks: {},
  turnLoads: {},
  chatHydrationBuffer: [],
  blueprints: [],
  workers: [],
  workerEventEpochs: {},
  workerTranscripts: {},
  pendingCheckpoints: [],
  checkpointEventEpoch: 0,
  boardEventEpoch: 0,
  workflowEventEpoch: 0,
  boardLoad: unloaded(),
  workflowRuns: [],
  workflowCatalog: [],
  sessionActivity: {},
  pendingSends: {},
  sessionViewEpoch: 0,
  findings: unloaded(),
  gitStatus: unloaded(),
  gitWorktreeTargets: {},
  gitWorktreeTargetVersions: {},
  gitWorktreeEpoch: 0,
  sidecarStatus: "connecting",
  isLoading: false,
  verifyDetectRevision: 0,
  extensionsRevision: 0,
  approvalsRevision: 0,
  modelPolicyRevision: 0,
  projectTrustRevision: 0,
};

function replaceTranscriptMessages(
  draft: Pick<AppState, "messages" | "transcriptToolCallRows">,
  messages: Message[],
): void {
  draft.messages = messages;
  draft.transcriptToolCallRows = indexTranscriptToolCallRows(messages);
}

function noteLiveTranscriptMessage(
  draft: Pick<AppState, "transcriptSessionId" | "messages" | "turnLoads">,
  message: Message,
): void {
  const sessionId = draft.transcriptSessionId?.trim();
  if (!sessionId) return;
  const parentId = message.role === MESSAGE_ROLE.TOOL ? message.tool_result?.assistant_message_id?.trim() : undefined;
  const parent = parentId ? draft.messages.find(row => row.id === parentId) : undefined;
  const entries = transcriptEntryKeysFromMessages(parent ? [parent, message] : [message], draft.turnLoads, sessionId);
  markTranscriptLiveEntries(sessionId, entries);
}

export function createAppStore(
  initial: Readonly<AppState> = INITIAL_APP_STATE,
): AppStore & { subscribeCodeScans: CodeScanSubscription } {
  const initialState = structuredClone(initial) as AppState;
  initialState.transcriptToolCallRows = indexTranscriptToolCallRows(initialState.messages);
  const [store, mutate] = createStore<AppState>(initialState);
  let pending = false;
  let editing = false;
  const views = new WeakMap<object, object>();

  // Ingestion and commands read their edits before the next event. Reactive
  // readers still track the native store and settle on Solid's normal turn.
  const readCurrent = <T>(read: () => T): T => {
    if (!pending || editing || getObserver()) return read();
    let value!: T;
    runWithOwner(null, () => mutate(() => { value = read(); }));
    return value;
  };
  const currentView = <T>(value: T): T => {
    if (!value || typeof value !== "object" || !Reflect.get(value, $PROXY)) return value;
    const cached = views.get(value);
    if (cached) return cached as T;
    const view = new Proxy(value, {
      get(target, key, receiver) {
        return currentView(readCurrent(() => Reflect.get(target, key, receiver)));
      },
      has(target, key) {
        return readCurrent(() => Reflect.has(target, key));
      },
      ownKeys(target) {
        return readCurrent(() => Reflect.ownKeys(target));
      },
      getOwnPropertyDescriptor(target, key) {
        return readCurrent(() => Reflect.getOwnPropertyDescriptor(target, key));
      },
    });
    views.set(value, view);
    return view;
  };
  const state = currentView(store);
  const setState: StoreSetter<AppState> = (update) => {
    const nested = editing;
    editing = true;
    try {
      mutate(update);
    } finally {
      editing = nested;
      if (!pending) {
        pending = true;
        queueMicrotask(() => { pending = false; });
      }
    }
  };
  let progressRevisionEpoch = initial.sessionViewEpoch;
  let findingsRevisionEpoch = initial.sessionViewEpoch;
  const freshQueueSessions = new Set<string>();
  const queueDrafts = new Map<string, QueueDraft>();
  if (initial.currentSession && initial.queueDraft) {
    queueDrafts.set(initial.currentSession.id.trim(), initial.queueDraft);
    freshQueueSessions.add(initial.currentSession.id.trim());
  }

  const rememberQueueDraft = (sessionId: string, draft: QueueDraft, authoritative = true): QueueDraft => {
    const current = queueDrafts.get(sessionId);
    if (current && (!authoritative || (freshQueueSessions.has(sessionId) && current.revision >= draft.revision))) return current;
    if (authoritative) freshQueueSessions.add(sessionId);
    queueDrafts.set(sessionId, draft);
    return draft;
  };

  const scanListeners = new Set<(event: CodeScanEvent) => void>();
  const subscribeCodeScans: CodeScanSubscription = (receive) => {
    scanListeners.add(receive);
    return () => { scanListeners.delete(receive); };
  };
  const workerRetention = new WorkerTranscriptRetention();
  const trimWorkerTranscripts = (childSessionId: string) => {
    const evicted = workerRetention.evictions(state.workerTranscripts, childSessionId);
    if (evicted.length) setState((draft) => {
      for (const id of evicted) delete draft.workerTranscripts[id];
    });
  };
  const observedRevisions = new TranscriptObservedRevisions();
  const llmCallOrder = createLlmCallOrderTracker();
  const residencyPolicy = (sessionId: string | undefined) => {
    const keepOrds = sessionId ? transcriptReaderReach(sessionId) : undefined;
    return keepOrds ? { keepOrds } : undefined;
  };
  const activityTracker = createSessionActivityTracker();
  const actions: AppStoreActions = {
    ...createSessionActivityActions(state, setState, llmCallOrder, activityTracker),
    ...createSessionCoordinationActions(state, setState),
    ...createGitCacheActions(setState),
    setSidecarStatus(status) {
      setState((draft) => { draft.sidecarStatus = status; });
    },
    setLoading(isLoading) {
      setState((draft) => { draft.isLoading = isLoading; });
    },
    installSessionBootstrap(bootstrap, sessionOverride, continuationFetch, expectedWorkerEventEpoch) {
      const session = sessionOverride ?? bootstrap.session;
      const sid = session.id.trim();
      applyBootstrapContinuations(session.project_id, bootstrap.continuations ?? [], continuationFetch);
      if (bootstrap.continuation_notice) applyContinuationNotice(session.project_id, bootstrap.continuation_notice);
      settleSessionModeIntent(actions, session);
      const queue = rememberQueueDraft(sid, bootstrap.queue);
      setState((draft) => {
        const sameSession = draft.currentSession?.id?.trim() === sid;
        const priorEpoch = draft.sessionViewEpoch;
        draft.sessionViewEpoch++;
        draft.currentSession = replaceSessionWithMode(draft.currentSession, session);
        const keepProgress =
          sameSession &&
          progressRevisionEpoch === priorEpoch &&
          draft.progress != null &&
          (bootstrap.progress == null || bootstrap.progress.revision < draft.progress.revision);
        progressRevisionEpoch = draft.sessionViewEpoch;
        if (!keepProgress) draft.progress = bootstrap.progress;
        draft.turnClock = bootstrap.turn_clock;
        const previousFindings = valueOf(draft.findings);
        const keepFindings =
          sameSession &&
          findingsRevisionEpoch === priorEpoch &&
          previousFindings != null &&
          (bootstrap.findings == null || bootstrap.findings.revision < previousFindings.revision);
        findingsRevisionEpoch = draft.sessionViewEpoch;
        if (!keepFindings) draft.findings = loaded(bootstrap.findings ?? null);
        draft.queueDraft = queue;
        draft.coordinatorRunContext = bootstrap.coordinator;
        mutateSessionActivity(draft, sid, (entry) => {
          entry.activities = activityTracker.reconcileBootstrap(sid, entry.activities, bootstrap.activities);
          reconcileBootstrapLlmCall(
            llmCallOrder,
            sid,
            entry,
            bootstrap.active_llm_call,
            session.status === SESSION_STATUS.BUSY,
            bootstrap.active_llm_call_seq,
            bootstrap.active_llm_call_epoch,
          );
        });
        const workerEpochMoved =
          sameSession &&
          expectedWorkerEventEpoch !== undefined &&
          (draft.workerEventEpochs[sid] ?? 0) !== expectedWorkerEventEpoch;
        if (!workerEpochMoved) {
          const replaced = draft.workers.filter((worker) => worker.parent_session_id?.trim() === sid);
          const otherWorkers = draft.workers.filter(
            (worker) => worker.parent_session_id?.trim() !== sid,
          );
          draft.workers = [...otherWorkers, ...bootstrap.workers];
          dropWorkerTranscripts(draft.workerTranscripts, replaced, bootstrap.workers);
        }
        draft.pendingCheckpoints = bootstrap.checkpoints.map(pendingFromEvent);
      });
      reconcilePendingOnQueueDraft({ state, actions }, sid, queue);
      replayForegroundBufferedMessages({ state, actions }, session.id);
    },
    setWorkers(workers) {
      setState((draft) => { draft.workers = workers; });
    },
    mergeSessionWorkers(sessionId, workers, expectedEventEpoch) {
      const sid = sessionId.trim();
      if (!sid) return false;
      let applied = false;
      setState((draft) => {
        if ((draft.workerEventEpochs[sid] ?? 0) !== expectedEventEpoch) {
          return;
        }
        draft.workerEventEpochs[sid] = expectedEventEpoch + 1;
        applied = true;
        const existingSlice = workersForSession(draft.workers, sid);
        const merged = reconcileSessionWorkersFromList(existingSlice, workers);
        if (workerTasksSliceEqual(existingSlice, merged)) return;
        const dropped = existingSlice.map((w) => w.id);
        const rest = draft.workers.filter((w) => !dropped.includes(w.id));
        draft.workers = [...rest, ...merged];
        dropWorkerTranscripts(draft.workerTranscripts, existingSlice, workers);
      });
      return applied;
    },
    applyWorkerTranscriptRows(childSessionId, rows) {
      if (!childSessionId || rows.length === 0) return;
      setState((draft) => {
        const cache = draft.workerTranscripts;
        const entry = cache[childSessionId];
        if (!entry) {
          let window = emptyTranscriptWindow();
          for (const row of rows) window = appendToTail(window, row);
          cache[childSessionId] = { window, rows: materializeTranscriptWindow(window), hydrated: false };
          return;
        }
        const positions = new Map(entry.rows.map((row, index) => [row.id, index]));
        let window = entry.window;
        let appended = false;
        for (const row of rows) {
          const id = row.id?.trim();
          if (!id) continue;
          const index = positions.get(id);
          if (index !== undefined) {
            const existing = entry.rows[index]!;
            if (latestMessageSnapshot(existing, row) === existing) continue;
            if (messageLiveFieldsEqual(existing, row)) continue;
            patchRowInWindow(window, row);
            entry.rows[index] = row;
            continue;
          }
          // Nonresident history stays durable until a page brings it back.
          if (window.hasMoreAfter || precedesLiveTail(window, row)) continue;
          window = appendToTail(window, row);
          appended = true;
        }
        if (!appended) return;
        entry.window = window;
        entry.rows = materializeTranscriptWindow(window);
      });
      trimWorkerTranscripts(childSessionId);
    },
    installWorkerTranscriptTail(childSessionId, page) {
      // An empty page leaves the run eligible for another hydration.
      if (!childSessionId || (page.messages?.length ?? 0) === 0) return;
      setState((draft) => {
        const cache = draft.workerTranscripts;
        const window = refreshTailWindow(cache[childSessionId]?.window ?? emptyTranscriptWindow(), transcriptWindowPage(page));
        cache[childSessionId] = { window, rows: materializeTranscriptWindow(window), hydrated: true };
      });
      trimWorkerTranscripts(childSessionId);
    },
    loadWorkerTranscriptPage(childSessionId, request, page) {
      let applied = false;
      setState((draft) => {
        const cache = draft.workerTranscripts;
        const entry = cache[childSessionId];
        const window = entry && applyTranscriptPage(entry.window, request, transcriptWindowPage(page));
        if (!entry || !window) return;
        entry.window = window;
        entry.rows = materializeTranscriptWindow(window);
        applied = true;
      });
      if (applied) trimWorkerTranscripts(childSessionId);
      return applied;
    },
    retainWorkerTranscript(childSessionId) {
      return workerRetention.retain(childSessionId);
    },
    invalidateSessionViewRequests() {
      freshQueueSessions.clear();
      setState((draft) => { draft.sessionViewEpoch++; });
    },
    noteSessionSeen(session) {
      setState((draft) => {
        const current = draft.currentSession;
        if (!current || current.id !== session.id) return;
        current.seen_at = session.seen_at;
      });
    },
    setCurrentSession(session) {
      if (session) settleSessionModeIntent(actions, session);
      setState((draft) => {
        if (draft.currentSession?.id !== session?.id) draft.sessionViewEpoch++;
        draft.currentSession = replaceSessionWithMode(draft.currentSession, session);
        draft.queueDraft = queueDrafts.get(session?.id.trim() ?? "");
      });
      const sid = session?.id?.trim();
      // Replay events buffered while this session was in the background.
      if (sid) {
        replayForegroundBufferedMessages({ state, actions }, sid);
      }
    },
    installTranscriptBaseline(sessionId, fetched, watermark, baseline) {
      const messages = observedRevisions.reconcile(sessionId, fetched, watermark);
      // Only initial hydration establishes the reveal baseline.
      const isFreshHydration =
        state.transcriptSessionId !== sessionId || state.messages.length === 0;
      const page = {
        messages,
        hasMoreBefore: baseline?.hasMoreBefore ?? false,
        hasMoreAfter: baseline?.hasMoreAfter ?? false,
        bounds: baseline?.bounds,
      };
      const merged = mergeTranscriptBaseline(sessionId, messages, watermark, {
        transcriptSessionId: state.transcriptSessionId,
        messages: state.messages,
        transcriptWatermark: state.transcriptWatermark,
      });
      const nextWatermark = merged.sessionChanged
        ? watermark
        : Math.max(state.transcriptWatermark, watermark);
      const nextTurnClocks = mergeTurnClocks(
        merged.sessionChanged ? {} : state.turnClocks,
        baseline?.turnClocks ?? [],
      );
      const nextTurnLoads = mergeTurnLoads(
        merged.sessionChanged ? {} : state.turnLoads,
        baseline?.turnLoads ?? [],
      );
      if (
        !merged.sessionChanged &&
        state.transcriptSessionId === sessionId &&
        messagesEqual(state.messages, merged.messages) &&
        nextWatermark === state.transcriptWatermark &&
        nextTurnClocks === state.turnClocks &&
        nextTurnLoads === state.turnLoads &&
        (!page.bounds ||
          (state.transcript.bounds?.firstOrd === page.bounds.firstOrd &&
            state.transcript.bounds?.lastOrd === page.bounds.lastOrd))
      ) {
        return;
      }
      const evicted: TranscriptEvictedPage[] = [];
      setState((draft) => {
        if (merged.sessionChanged) {
          draft.transcriptWatermark = 0;
          draft.transcript = installTailWindow(emptyTranscriptWindow(), page, {
            resetPages: true,
          });
        } else {
          draft.transcript = mergeIntoTail(draft.transcript, page, watermark, {
            ...residencyPolicy(sessionId),
            evicted,
          });
        }
        replaceTranscriptMessages(draft, materializeTranscriptWindow(draft.transcript));
        draft.transcriptSessionId = sessionId;
        draft.transcriptWatermark = nextWatermark;
        draft.turnClocks = nextTurnClocks;
        draft.turnLoads = nextTurnLoads;
      });
      traceTranscriptPageEvictions(evicted);
      // Reconciliation preserves the live reveal baseline.
      if (isFreshHydration) {
        markTranscriptSessionHydrated(sessionId);
        noteVisualArtifactIntroBaseline(merged.messages);
      }
    },
    loadTranscriptPage(request, page) {
      const sessionId = state.transcriptSessionId?.trim();
      const messages = sessionId
        ? observedRevisions.reconcile(sessionId, page.messages, page.watermark)
        : page.messages;
      let applied = false;
      const evicted: TranscriptEvictedPage[] = [];
      setState((draft) => {
        const next = applyTranscriptPage(
          draft.transcript,
          request,
          transcriptWindowPage({ ...page, messages }),
          { ...residencyPolicy(sessionId), evicted },
        );
        if (!next) return;
        draft.transcript = next;
        replaceTranscriptMessages(draft, materializeTranscriptWindow(next));
        draft.turnClocks = mergeTurnClocks(draft.turnClocks, Object.values(page.turn_clocks));
        draft.turnLoads = mergeTurnLoads(draft.turnLoads, Object.values(page.turn_loads).flat());
        applied = true;
      });
      traceTranscriptPageEvictions(evicted);
      // Paged history enters quietly without per-row key retention.
      if (applied && sessionId) {
        markTranscriptSessionHydrated(sessionId);
      }
      return applied;
    },
    trimTranscriptPages(preferEdge) {
      const sessionId = state.transcriptSessionId?.trim();
      if (residentPageOrds(state.transcript.pages) <= TRANSCRIPT_RESIDENT_ORD_BUDGET) return;
      const evicted: TranscriptEvictedPage[] = [];
      setState((draft) => {
        const next = trimOldestPages(draft.transcript, {
          ...residencyPolicy(sessionId),
          preferEdge,
          evicted,
        });
        if (next === draft.transcript) return;
        draft.transcript = next;
        replaceTranscriptMessages(draft, materializeTranscriptWindow(next));
      });
      traceTranscriptPageEvictions(evicted);
    },
    resetOlderTranscriptPages() {
      const sessionId = state.transcriptSessionId?.trim();
      if (sessionId) releaseAdmittedTranscriptReach(sessionId);
      setState((draft) => {
        draft.transcript = resetOlderPages(draft.transcript);
        replaceTranscriptMessages(draft, materializeTranscriptWindow(draft.transcript));
      });
    },
    upsertMessage(message) {
      const id = message.id?.trim();
      if (!id) return false;
      const seq = message.seq ?? 0;
      let applied = false;
      setState((draft) => {
        // New rows compare against the preceding watermark.
        const watermarkBeforeUpsert = draft.transcriptWatermark;
        if (seq > draft.transcriptWatermark) {
          draft.transcriptWatermark = seq;
        }
        const idx = draft.messages.findIndex((m) => m.id === id);
        if (idx >= 0) {
          const existing = draft.messages[idx]!;
          // Events are full-row snapshots; the newest seq is the row.
          if (latestMessageSnapshot(existing, message) === existing) return;
          if (messageLiveFieldsEqual(existing, message)) return;
          if (!patchRowInWindow(draft.transcript, message)) {
            // Missing sparse rows cannot be appended at the live tip.
            observedRevisions.note(draft.transcriptSessionId, message);
            return;
          }
          // Record live eligibility before publishing so mounted subscribers animate.
          noteLiveTranscriptMessage(draft, message);
          // Keep the existing array slot.
          updateTranscriptToolCallRows(draft.transcriptToolCallRows, message, existing);
          draft.messages[idx] = message;
          applied = true;
          return;
        }
        // New ids at or below the baseline watermark are stale.
        if (seq > 0 && seq <= watermarkBeforeUpsert) return;
        // Unknown older rows return with their paged transcript window.
        if (precedesLiveTail(draft.transcript, message)) {
          observedRevisions.note(draft.transcriptSessionId, message);
          return;
        }
        const sessionId = draft.transcriptSessionId?.trim();
        noteLiveTranscriptMessage(draft, message);
        const evicted: TranscriptEvictedPage[] = [];
        draft.transcript = appendToTail(draft.transcript, message, { ...residencyPolicy(sessionId), evicted });
        traceTranscriptPageEvictions(evicted);
        const messages = materializeTranscriptWindow(draft.transcript);
        if (evicted.length > 0) {
          replaceTranscriptMessages(draft, messages);
        } else {
          draft.messages = messages;
          updateTranscriptToolCallRows(draft.transcriptToolCallRows, message);
        }
        applied = true;
      });
      return applied;
    },
    bufferHydrationMessageEvent(event) {
      setState((draft) => { draft.chatHydrationBuffer = [...draft.chatHydrationBuffer, event]; });
    },
    takeHydrationBuffer() {
      const buffered = state.chatHydrationBuffer;
      if (buffered.length > 0) {
        setState((draft) => { draft.chatHydrationBuffer = []; });
      }
      return buffered;
    },
    clearChatForSessionSwitch(hydrationLock) {
      clearTranscriptEntryMemory();
      clearVisualArtifactSessionMemory();
      clearDraftVersionCache();
      clearChatContentCache();
      setState((draft) => {
        draft.sessionViewEpoch++;
        replaceTranscriptMessages(draft, []);
        draft.transcript = emptyTranscriptWindow();
        draft.transcriptSessionId = undefined;
        draft.transcriptWatermark = 0;
        draft.turnClocks = {};
        draft.turnLoads = {};
        draft.chatHydrationBuffer = [];
        draft.workerTranscripts = {};
        // Project exit ends every session event stream.
        draft.sessionActivity = {};
        draft.pendingSends = {};
        draft.contextUsage = undefined;
        draft.progress = undefined;
        draft.turnClock = undefined;
        draft.gitStatus = unloaded();
        draft.gitRepos = undefined;
        draft.gitActiveRepoId = undefined;
        draft.gitScopePin = undefined;
        draft.queueDraft = undefined;
        draft.findings = unloaded();
        draft.board = undefined;
        draft.boardLoad = unloaded();
        draft.boardEventEpoch = 0;
        draft.pendingCheckpoints = [];
        draft.checkpointEventEpoch = 0;
        draft.activeWorkflowRun = undefined;
        draft.workflowRuns = [];
        draft.coordinatorRunContext = undefined;
        // Clear the outgoing session before the next foreground arrives.
        draft.currentSession = undefined;
        draft.chatHydrationLock = hydrationLock?.trim() || undefined;
      });
    },
    beginSessionResumeSwitch(hydrationLock) {
      setState((draft) => {
        draft.sessionViewEpoch++;
        // Hydration replaces chat slices; companion slices stay until that lands.
        draft.chatHydrationBuffer = [];
        draft.pendingSends = {};
        draft.chatHydrationLock = hydrationLock?.trim() || undefined;
      });
    },
    completeChatSessionHydration() {
      setState((draft) => { delete draft.chatHydrationLock; });
    },
    resetChatForSessionSwitch() {
      clearTranscriptEntryMemory();
      clearVisualArtifactSessionMemory();
      setState((draft) => { draft.sessionViewEpoch++; });
      setState((draft) => replaceTranscriptMessages(draft, []));
      setState((draft) => { draft.transcript = emptyTranscriptWindow(); });
      setState((draft) => { delete draft.transcriptSessionId; });
      setState((draft) => { draft.transcriptWatermark = 0; });
      setState((draft) => { draft.turnClocks = {}; });
      setState((draft) => { draft.turnLoads = {}; });
      setState((draft) => { draft.chatHydrationBuffer = []; });
      // Replace keyed record slices atomically.
      setState((draft) => {
        draft.workerTranscripts = {};
        draft.sessionActivity = {};
        draft.pendingSends = {};
      });
      setState((draft) => { delete draft.contextUsage; });
      setState((draft) => { delete draft.turnClock; });
      setState((draft) => { delete draft.currentSession; });
      setState((draft) => { draft.pendingCheckpoints = []; });
      setState((draft) => { draft.checkpointEventEpoch = 0; });
      setState((draft) => { delete draft.activeWorkflowRun; });
      setState((draft) => { draft.workflowRuns = []; });
      setState((draft) => { draft.workflowCatalog = []; });
      setState((draft) => { draft.blueprints = []; });
      setState((draft) => { delete draft.coordinatorRunContext; });
      setState((draft) => { delete draft.latestCodeScan; });
      setState((draft) => { delete draft.board; });
      setState((draft) => { draft.boardEventEpoch = 0; });
      setState((draft) => { delete draft.chatHydrationLock; });
    },
    setFindings(sessionId, epoch, digest) {
      setState((draft) => {
        if (draft.currentSession?.id?.trim() !== sessionId.trim() || draft.sessionViewEpoch !== epoch) return;
        const previous = valueOf(draft.findings);
        if (findingsRevisionEpoch === epoch && digest && previous && digest.revision < previous.revision) return;
        findingsRevisionEpoch = epoch;
        draft.findings = loaded(digest ?? null);
      });
    },
    setFindingsLoadFailed(sessionId, epoch, err) {
      setState((draft) => {
        if (draft.currentSession?.id?.trim() !== sessionId.trim() || draft.sessionViewEpoch !== epoch) return;
        // A failed refresh preserves the displayed digest.
        draft.findings = loadFailed(err, draft.findings);
      });
    },
    setTurnLoad(event) {
      setState((draft) => {
        if (draft.transcriptSessionId !== event.session_id.trim()) return;
        draft.turnLoads = mergeTurnLoads(draft.turnLoads, [event]);
      });
    },
    setTurnClock(event) {
      setState((draft) => {
        const sessionId = event.session_id.trim();
        if (draft.transcriptSessionId === sessionId) {
          draft.turnClocks = mergeTurnClocks(draft.turnClocks, [event]);
        }
        // Background clocks do not repaint the foreground.
        if (draft.currentSession?.id !== sessionId) return;
        draft.turnClock = event;
      });
    },
    setProgress(sessionId, epoch, digest) {
      setState((draft) => {
        if (draft.currentSession?.id?.trim() !== sessionId.trim() || draft.sessionViewEpoch !== epoch) return;
        if (progressRevisionEpoch === epoch && digest && draft.progress && digest.revision < draft.progress.revision) return;
        progressRevisionEpoch = epoch;
        draft.progress = digest;
      });
    },
    setQueueDraft(sessionId, epoch, queueDraft) {
      const sid = sessionId.trim();
      if (state.currentSession?.id.trim() !== sid || state.sessionViewEpoch !== epoch) return false;
      const queue = rememberQueueDraft(sid, queueDraft);
      setState((draft) => { draft.queueDraft = queue; });
      reconcilePendingOnQueueDraft({ state, actions }, sid, queue);
      return queue === queueDraft;
    },
    bumpVerifyDetectRevision() {
      setState((draft) => { draft.verifyDetectRevision++; });
    },
    bumpExtensionsRevision() {
      setState((draft) => { draft.extensionsRevision++; });
    },
    bumpApprovalsRevision() {
      setState((draft) => { draft.approvalsRevision++; });
    },
    bumpModelPolicyRevision() {
      setState((draft) => { draft.modelPolicyRevision++; });
    },
    bumpProjectTrustRevision() {
      setState((draft) => { draft.projectTrustRevision++; });
    },
    setCoordinatorRunContext(sessionId, epoch, ctx) {
      setState((draft) => {
        if (draft.currentSession?.id?.trim() !== sessionId.trim() || draft.sessionViewEpoch !== epoch) return;
        draft.coordinatorRunContext = ctx;
      });
    },
    setSessionTitle(sessionId, title) {
      const nextTitle = title.trim();
      if (!nextTitle || state.currentSession?.id !== sessionId) return;
      setState((draft) => {
        if (draft.currentSession) Object.assign(draft.currentSession, { title: nextTitle });
      });
    },
    markSessionArchived(sessionId, archived) {
      if (state.currentSession?.id !== sessionId) return;
      setState((draft) => {
        if (!draft.currentSession) return;
        if (archived) draft.currentSession.archived_at = new Date().toISOString();
        else delete draft.currentSession.archived_at;
      });
    },
    applySessionMode(sessionId, projection) {
      if (projection.mode === undefined && projection.started === undefined) return;
      const current = state.currentSession;
      const updated = current && sessionReceivesMode(current, sessionId)
        ? mergeSessionMode(current, projection)
        : undefined;
      if (updated && current !== updated) {
        setState((draft) => { draft.currentSession = updated; });
      }
      settleSessionModeIntent(actions, {
        id: sessionId,
        mode: updated?.mode ?? projection.mode,
        started: updated?.started ?? projection.started,
      });
    },
    mergeSession(event) {
      actions.applySessionMode(event.id, event);
      setState((draft) => {
        if (draft.currentSession?.id !== event.id) return;
        // A snapshot can land after the update that superseded it. A status
        // the machine cannot re-enter proves that, so only the status is dropped.
        const status = isEnterableSessionStatus(event.status)
          ? event.status
          : draft.currentSession.status;
        draft.currentSession = {
          ...draft.currentSession,
          status,
          ...(event.title?.trim() ? { title: event.title.trim() } : {}),
          ui: event.ui ?? draft.currentSession.ui,
          ...(typeof event.untrusted_content === "boolean"
            ? { untrusted_content: event.untrusted_content }
            : {}),
          ...(typeof event.current_turn === "number"
            ? { current_turn: event.current_turn }
            : {}),
          // The host omits a false prompt_pending.
          prompt_pending: event.prompt_pending === true,
          updated_at: new Date().toISOString(),
        };
        // host_error is published by SSE dispatch (any session), not here.
        if (status === "idle") {
          draft.coordinatorLoopProgress = undefined;
          // Host leases span idle gaps and close on their own done events.
          mutateSessionActivity(draft, event.id, (entry) => {
            entry.llmTurn = undefined;
          });
        }
      });
    },
    updateWorker(event) {
      const taskId = event.worker_id?.trim();
      if (!taskId) return;
      if (isWorkerStatusTerminal(event.status)) {
        notifyWorkerRoundCompleted(taskId);
      }
      let boundChildSessionId: string | undefined;
      setState((draft) => {
        const idx = draft.workers.findIndex((w) => w.id === taskId);
        const parentSessionId =
          event.parent_session_id?.trim() ||
          (idx >= 0 ? draft.workers[idx]?.parent_session_id?.trim() : "");
        if (parentSessionId) {
          draft.workerEventEpochs[parentSessionId] =
            (draft.workerEventEpochs[parentSessionId] ?? 0) + 1;
        }
        if (idx >= 0) {
          const row = draft.workers[idx]!;
          const mergeStatus = event.merge_status ?? row.merge_status;
          const nextChild =
            event.child_session_id?.trim() || row.child_session_id?.trim();
          if (
            nextChild &&
            nextChild !== row.child_session_id?.trim()
          ) {
            boundChildSessionId = nextChild;
          }
          const next: WorkerTask = {
            ...row,
            label: event.label,
            project_id: event.project_id ?? row.project_id,
            status: event.status,
            worker_record_id:
              event.worker_record_id?.trim() || row.worker_record_id,
            worker_name: event.worker_name?.trim() || row.worker_name,
            round: event.round ?? row.round,
            result_handle: event.result_handle?.trim() || row.result_handle,
            result_disposition:
              event.result_disposition ?? row.result_disposition,
            shelve_reason: event.shelve_reason?.trim() || row.shelve_reason,
            review_of: event.review_of?.trim() || row.review_of,
            parked_reason:
              event.parked_reason?.trim() ||
              (event.status === WORKER_STATUS.WAITING ? row.parked_reason : undefined),
            parked_until_at:
              event.parked_until_at?.trim() ||
              (event.status === WORKER_STATUS.WAITING ? row.parked_until_at : undefined),
            agent_type: event.agent_type?.trim() || row.agent_type,
            child_session_id: nextChild || undefined,
            parent_session_id:
              event.parent_session_id?.trim() || row.parent_session_id,
            brief: event.brief?.trim() || row.brief,
            merge_status: mergeStatus,
            dependencies: event.dependencies ?? row.dependencies,
            result: event.result ?? row.result,
            failure: event.failure ?? row.failure,
            error: event.error ?? row.error,
            ...mergedWorkerProgressFromEvent(row, event),
            context_usage: event.context_usage ?? row.context_usage,
            workspace_kind: event.workspace_kind ?? row.workspace_kind,
            scope: event.scope ?? row.scope,
            workspace_preparation:
              event.workspace_preparation ??
              (event.status === WORKER_STATUS.RUNNING
                ? row.workspace_preparation
                : undefined),
          };
          if (workerStoreFingerprint(row) === workerStoreFingerprint(next)) {
            return;
          }
          draft.workers[idx] = next;
          return;
        }
        const child = event.child_session_id?.trim();
        if (child) boundChildSessionId = child;
        draft.workers.push({
          id: taskId,
          project_id: event.project_id,
          label: event.label,
          worker_record_id: event.worker_record_id?.trim() || undefined,
          worker_name: event.worker_name?.trim() || undefined,
          round: event.round,
          result_handle: event.result_handle?.trim() || undefined,
          result_disposition: event.result_disposition,
          shelve_reason: event.shelve_reason?.trim() || undefined,
          review_of: event.review_of?.trim() || undefined,
          parked_reason: event.parked_reason?.trim() || undefined,
          parked_until_at: event.parked_until_at?.trim() || undefined,
          agent_type: event.agent_type?.trim() || "worker",
          status: event.status,
          child_session_id: child || undefined,
          parent_session_id: event.parent_session_id?.trim() || undefined,
          brief: event.brief?.trim() || undefined,
          workspace_kind: event.workspace_kind,
          scope: event.scope,
          merge_status: event.merge_status,
          dependencies: event.dependencies,
          result: event.result,
          failure: event.failure,
          error: event.error,
          tool_loops_used: event.tool_loops_used,
          tool_calls_used: event.tool_calls_used,
          turn_tool_calls: event.turn_tool_calls,
          turn_tools_done: event.turn_tools_done,
          context_usage: event.context_usage,
          workspace_preparation: event.workspace_preparation,
          created_at: new Date().toISOString(),
        });
      });
      if (boundChildSessionId) {
        replayBufferedChildMessageEvents(
          { state, actions },
          boundChildSessionId,
        );
      }
    },
    addCodeScan(event) {
      // Identical summaries can announce newly committed finding history.
      const occurrence = { ...event };
      setState((draft) => { draft.latestCodeScan = occurrence; });
      for (const receive of scanListeners) receive(occurrence);
    },
    clearLatestCodeScan() {
      setState((draft) => { delete draft.latestCodeScan; });
    },
    restoreSessionChatSnapshot(snapshot) {
      const sessionId = snapshot.scope.sessionId.trim();
      const transcript = copyTranscriptWindow(snapshot.transcript);
      const messages = materializeTranscriptWindow(transcript);
      const transcriptToolCallRows = indexTranscriptToolCallRows(messages);
      const turnClocks = mergeTurnClocks({}, snapshot.turnClocks);
      const turnLoads = mergeTurnLoads({}, snapshot.turnLoads);
      const workflowRuns = snapshot.workflowRuns.slice();
      const workflowCatalog = snapshot.workflowCatalog.slice();
      const blueprints = snapshot.blueprints.slice();
      const pendingCheckpoints = snapshot.pendingCheckpoints.slice();
      const workers = snapshot.workers.slice();
      const droppedWorkerTranscriptKeys: string[] = [];
      for (const worker of workers) {
        const key = workerTranscriptKey(worker);
        if (worker.parent_session_id?.trim() === sessionId && key) {
          droppedWorkerTranscriptKeys.push(key);
        }
      }
      const workerTranscriptEntries = Object.entries(snapshot.workerTranscripts).map(
        ([id, entry]) => {
          const window = copyTranscriptWindow(entry.window);
          return [id, { window, rows: materializeTranscriptWindow(window), hydrated: false }] as const;
        },
      );
      noteVisualArtifactIntroBaseline(messages);
      settleSessionModeIntent(actions, snapshot.session);
      markTranscriptSessionHydrated(sessionId);
      setState((draft) => {
        applySessionSnapshotToDraft(draft, {
          sessionId, nextSession: replaceSessionWithMode(draft.currentSession, snapshot.session),
          queueDraft: snapshot.queueDraft ? rememberQueueDraft(sessionId, snapshot.queueDraft, false) : queueDrafts.get(sessionId),
          transcript, messages, transcriptToolCallRows, transcriptWatermark: snapshot.transcriptWatermark,
          turnClocks, turnLoads, activeWorkflowRun: snapshot.activeWorkflowRun, workflowRuns, workflowCatalog,
          blueprints, pendingCheckpoints, workers, droppedWorkerTranscriptKeys, workerTranscriptEntries,
        });
      });
    },
  };

  return { state, actions, subscribeCodeScans };
}

/** Map local project path to registry UUID for SSE + scoped GETs. */

export function projectIdForPath(
  projects: readonly Project[],
  projectDir: string,
): string | undefined {
  return projects.find((p) => projectMatchesDir(p, projectDir))?.id;
}
