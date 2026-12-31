import {confirmDeletedSession} from "./session-request-lifetime.ts";
import { evictSharedReads } from "./http.ts";
import { applyActionContinuation, applyContinuationNotice, resetContinuationNotices } from "../notices/continuation-notices.ts";
import { applyCachedSessionMode } from "../chat/session/session-chat-cache.ts";
import { rebaseSessionModeIntents } from "../chat/session/session-mode-state.ts";
import { deliverSourceOperationCompletion } from "./source-operation-completion.ts";
import { traceSourceViewDelivery } from "./source-view-event-trace.ts";
import {
  clearSessionHostErrorNotices,
  publishSessionHostError,
} from "../notices/notice-store.ts";
import { publishGroundingEventNotice } from "../notices/grounding-notice.ts";
import type { BackendConnection } from "../platform/connection/backend.ts";
import type { AppStoreActions } from "../store/app-state-model.ts";
import { createStoreBoardCoalescer } from "../store/board-sync.ts";
import {
  buildEventsUrl,
  parseEventEnvelope,
  readAuthenticatedSSE,
} from "./events-sse.ts";
import { applyMessageEvent } from "../chat/transcript/projection/message-events.ts";
import { sweepPendingOnIdle } from "../chat/send/pending-sends.ts";
import {
  createEventDeliveryQueue,
  type EventDeliveryQueue,
} from "./event-delivery-queue.ts";
import { applyBackgroundProcessEvent } from "../chat/tool/background-process-store.ts";
import { applyPreviewEvent } from "../chat/visual/preview-store.ts";
import { applyChatVault } from "../chat/vault/chat-vault-store.ts";
import { invalidateInvocationRecordings } from "../chat/visual/invocation-recording-store.ts";
import { normalizeWorkerEvent } from "../chat/worker/workers-model.ts";
import type { AppStore, SidecarStatus } from "../store/app-state-model.ts";
import type { EventPayloadMap } from "./event-payloads.generated.ts";
import type { EventEnvelope, EventScope, EventTopic } from "./types.ts";
import { isSidecarEstablished } from "../platform/connection/sidecar-status.ts";
import { applyTurnOutcome } from "../chat/recovery/turn-outcome.ts";
import { invalidateApprovalGrantsCache } from "../settings/security/approval-grants-cache.ts";
import {
  EVENT_TOPIC_DEN_DISPATCH,
  EVENT_TOPIC_DEN_DISPATCH_MODE,
} from "./event-topics.generated.ts";
import { LycaonApiError } from "./http.ts";
import { resetSessionSnapshotReads, sessionSnapshotReadFence } from "./session-snapshot-refresh.ts";
import { invalidateWatchesForReconnect } from "../watches/watches-store.ts";
import {
  forgetSessionRevisions,
  sessionModeRevisionWatermarks,
  sessionRevisionWatermarks,
  takeSessionModeFields,
} from "./session-event-revisions.ts";
import {
  API_ERROR_CODE,
  CHECKPOINT_KIND,
  CHECKPOINT_STATUS,
  EVENT_SCOPE_KIND,
  EVENT_TOPIC,
  SESSION_EVENT_ACTION,
  SESSION_IDLE_DISPOSITION,
  SESSION_STATUS,
} from "./vocab.generated.ts";

/** Starts a new backend connection generation for this store. */
export function resetSessionEventRevisions(storeActions: AppStoreActions): void {
  resetContinuationNotices();
  forgetSessionRevisions(storeActions);
  rebaseSessionModeIntents(storeActions);
  resetSessionSnapshotReads(storeActions);
  invalidateWatchesForReconnect();
}

/** Idle stream heartbeat. */
const SSE_HEARTBEAT_PREFIX = ": ping";

/** Fallback REST refetch when SSE is disconnected. */
const SSE_FALLBACK_REFETCH_MS = 120_000;

/** AppState slices invalidated when a topic event arrives. */
export type StoreInvalidation =
  | "session"
  | "projects"
  | "blueprints"
  | "workflows"
  | "workers"
  | "board"
  | "cost"
  | "mcp"
  | "providers"
  | "model_policy"
  | "settings"
  | "findings"
  | "progress"
  | "queue"
  | "readiness";

export const TOPIC_STORE_INVALIDATION: Readonly<
  Record<EventTopic, readonly StoreInvalidation[]>
> = {
  session: ["session"],
  message: [],
  // The topic handler applies worker events to their rows.
  worker: [],
  checkpoint: ["session"],
  // The coalescer applies board snapshots.
  board: [],
  cost: ["cost"],
  llm: ["session"],
  // The topic handler replaces one chat's presence.
  agent_presence: [],
  activity: [],
  continuation: [],
  continuation_notice: [],
  oar: [],
  // The topic handler owns the scan store.
  scan: [],
  providers: ["providers"],
  model_policy: ["model_policy"],
  // Settings dispatch by facet.
  settings: [],
  // Refetch reconciles workflow catalog changes.
  workflow: ["workflows", "session"],
  grounding: ["session"],
  findings: ["findings"],
  progress: ["progress"],
  queue: ["queue"],
  project: ["projects"],
  project_background: [],
  process: [],
  preview: [],
  // The payload contains the complete attention view.
  attention: [],
  // The handler controls project opening.
  cli_open: [],
  // The gallery reloads artifact metadata.
  artifact: [],
  // Topic handlers update inventory and buffers.
  source_changed: [],
  // The handler applies the request's state to the file operation store.
  source_operation: [],
  // Summaries subscribed to the root re-read its index.
  source_index: [],
  source_view: [],
  file_briefing: [],
  briefing: [],
  // Topic handlers update document caches.
  editor_document: [],
  // Clients tick locally between clock edges.
  turn_clock: [],
  chat_vault: [],
  // The handler folds the receipt into the transcript's turn loads.
  turn_load: [],
  preflight: ["readiness"],
  "watch.updated": [],
  "watch_run.updated": [],
};

export type EventHandler<T> = (event: T, scope: EventScope) => void;

export type TopicHandlers = {
  [K in EventTopic]?: EventHandler<EventPayloadMap[K]>;
};

export interface EventSubscriptionOptions {
  /** Full store for transcript message patches (topic message). */
  appStore?: AppStore;
  /** Patch store from topic payloads. */
  storeActions?: AppStoreActions;
  /** Called with invalidated store keys. */
  onInvalidate?: (keys: readonly StoreInvalidation[], scope: EventScope) => void;
  /** Per-facet settings dispatch: receives the event's area. */
  onSettingsEvent?: (event: EventPayloadMap["settings"], scope: EventScope) => void;
  /** Override default SSE_FALLBACK_REFETCH_MS. */
  fallbackRefetchMs?: number;
  onReconnectAttempt?: (attempt: number, delayMs: number) => void;
  onOpen?: (reason: EventOpenReason) => void;
  onError?: (err: unknown) => void;
  /** Rebuild authoritative state after an event-stream gap; may return a cursor. */
  onReconcile?: (reason: EventReconcileReason) => string | undefined | void | Promise<string | undefined | void>;
  /** Inject stream reader for tests. */
  connect?: (
    connection: BackendConnection,
    projectId: string,
    signal: AbortSignal,
    after?: string,
  ) => AsyncGenerator<{ data?: string; comment?: string }>;
}

export type EventReconcileReason = "disconnected" | "replay_unavailable";
export type EventOpenReason = "initial" | "resume" | "reconnect";

export type EventSubscription = {
  close: () => Promise<void>;
  url: string;
  /** Resolves when the stream first connects. */
  ready: Promise<void>;
  /** Skip reconnect backoff — e.g. when the window regains focus. */
  wakeReconnect: () => void;
  /** Rebuild the stream from a snapshot boundary. */
  resumeAfter: (cursor: string) => void;
};

function waitReconnectDelay(
  ms: number,
  wakes: Set<() => void>,
): Promise<void> {
  if (ms <= 0) return Promise.resolve();
  return new Promise((resolve) => {
    const wake = () => {
      clearTimeout(timer);
      wakes.delete(wake);
      resolve();
    };
    const timer = setTimeout(() => {
      wakes.delete(wake);
      resolve();
    }, ms);
    wakes.add(wake);
  });
}

function replayBoundary(err: unknown): string | undefined {
  if (
    !(err instanceof LycaonApiError) ||
    err.code !== API_ERROR_CODE.EVENT_REPLAY_UNAVAILABLE
  ) {
    return undefined;
  }
  const cursor = err.details?.event_cursor;
  return typeof cursor === "string" ? cursor.trim() : "";
}

/** Capped exponential reconnect delay. */
export function reconnectDelayMs(attempt: number): number {
  return Math.min(60_000, 1000 * 2 ** Math.min(attempt, 6));
}

/** Failed reconnects allowed before reporting disconnection. */
export const SSE_DISCONNECTED_AFTER_ATTEMPTS = 4;

/** Status for a reconnect loop with consecutive failures. */
export function reconnectStatus(
  attempt: number,
  established: boolean,
): SidecarStatus {
  if (attempt >= SSE_DISCONNECTED_AFTER_ATTEMPTS) return "disconnected";
  if (attempt === 0 && !established) return "connecting";
  return "reconnecting";
}

/** Returns true for SSE comment heartbeats (`: ping\\n\\n`). */
export function isHeartbeatComment(data: string): boolean {
  return data.startsWith(SSE_HEARTBEAT_PREFIX);
}

/** Host replay buffer is 4096 events; retain 2x per connection so replay never repeats one-time effects. */
const SIDE_EFFECT_EVENT_ID_CAP = 8192;
const connectionSideEffects = new WeakMap<
  BackendConnection,
  { ids: Set<string>; order: string[] }
>();

function sideEffectTracker(connection: BackendConnection): {
  has: (eventId: string) => boolean;
  mark: (eventId: string) => void;
} {
  let state = connectionSideEffects.get(connection);
  if (!state) {
    state = { ids: new Set(), order: [] };
    connectionSideEffects.set(connection, state);
  }
  const bucket = state;
  return {
    has: (eventId: string) => eventId !== "" && bucket.ids.has(eventId),
    mark: (eventId: string) => {
      if (!eventId || bucket.ids.has(eventId)) return;
      bucket.ids.add(eventId);
      bucket.order.push(eventId);
      if (bucket.order.length > SIDE_EFFECT_EVENT_ID_CAP) {
        const expired = bucket.order.shift();
        if (expired) bucket.ids.delete(expired);
      }
    },
  };
}

function dispatchTopic(
  envelope: EventEnvelope,
  handlers: TopicHandlers,
  storeActions?: AppStoreActions,
  appStore?: AppStore,
  firstEffect = true,
): void {
  const handler = handlers[envelope.topic];
  if (handler) {
    (handler as EventHandler<unknown>)(envelope.data, envelope.scope);
  }
  if (!storeActions) return;
  if (EVENT_TOPIC_DEN_DISPATCH[envelope.topic] === EVENT_TOPIC_DEN_DISPATCH_MODE.SUBSCRIBER) return;
  switch (envelope.topic) {
    case EVENT_TOPIC.SESSION: {
      const { mode: _mode, started: _started, ...session } = envelope.data;
      if (session.action === SESSION_EVENT_ACTION.DELETED) break;
      storeActions.mergeSession(session);
      if (!session.host_error && session.idle_disposition === SESSION_IDLE_DISPOSITION.COMPLETED) {
        // Completed turns clear their session-scoped host errors.
        clearSessionHostErrorNotices(session.id);
      }
      applyTurnOutcome(session);
      break;
    }
    case EVENT_TOPIC.WORKER:
      storeActions.updateWorker(normalizeWorkerEvent(envelope.data, envelope.scope), {
        notifyRoundCompleted: firstEffect,
      });
      break;
    case EVENT_TOPIC.SCAN:
      storeActions.addCodeScan(envelope.data, { notifyListeners: firstEffect });
      break;
    case EVENT_TOPIC.LLM:
      storeActions.setLLMCallStatus(envelope.data);
      break;
    case EVENT_TOPIC.CONTINUATION:
      if (envelope.scope.kind === EVENT_SCOPE_KIND.SESSION) applyActionContinuation(envelope.scope.project_id, envelope.data);
      break;
    case EVENT_TOPIC.CONTINUATION_NOTICE:
      if (envelope.scope.kind === EVENT_SCOPE_KIND.SESSION) applyContinuationNotice(envelope.scope.project_id, envelope.data);
      break;
    case EVENT_TOPIC.ACTIVITY:
      storeActions.setActivity(envelope.data);
      break;
    // Runs apply before coalesced message references.
    case EVENT_TOPIC.WORKFLOW:
      storeActions.applyWorkflowRunEvent(envelope.data);
      break;
    case EVENT_TOPIC.CHAT_VAULT:
      applyChatVault(envelope.data);
      break;
    case EVENT_TOPIC.TURN_CLOCK:
      storeActions.setTurnClock(envelope.data);
      break;
    case EVENT_TOPIC.TURN_LOAD:
      storeActions.setTurnLoad(envelope.data);
      break;
    case EVENT_TOPIC.CHECKPOINT:
      if (envelope.data.kind === CHECKPOINT_KIND.TOOL_APPROVAL && envelope.data.status === CHECKPOINT_STATUS.APPROVED) {
        invalidateApprovalGrantsCache();
        storeActions.bumpApprovalsRevision();
      }
      storeActions.mergeCheckpoint(envelope.data);
      break;
    case EVENT_TOPIC.MESSAGE:
      if (appStore) applyMessageEvent(appStore, envelope.data);
      break;
    default:
      throw new Error(`Unhandled store-dispatched event topic: ${String(envelope.topic)}`);
  }
}

/** Subscribe to host events with topic dispatch and invalidation. */
export function subscribeEvents(
  connection: BackendConnection,
  projectId: string,
  handlers: TopicHandlers = {},
  options: EventSubscriptionOptions = {},
): EventSubscription {
  const url = buildEventsUrl(connection, projectId);
  let closed = false;
  let attempt = 0;
  let afterCursor = "";
  let runVersion = 0;
  const wakeDelays = new Set<() => void>();
  const wakeAllDelays = () => {
    for (const wake of [...wakeDelays]) {
      wakeDelays.delete(wake);
      wake();
    }
  };
  const boardCoalescer = options.storeActions
    ? createStoreBoardCoalescer(options.storeActions, options.appStore?.state)
    : undefined;
  const revisionContext = options.storeActions ?? options.appStore?.actions ?? handlers;
  const sessionRevisions = sessionRevisionWatermarks(revisionContext);
  const modeRevisions = sessionModeRevisionWatermarks(revisionContext);
  const snapshotReads = sessionSnapshotReadFence(revisionContext);
  const seenEventIds = new Set<string>();
  const seenEventOrder: string[] = [];
  const sideEffects = sideEffectTracker(connection);
  let controller = new AbortController();
  const streams = new Set<Promise<void>>();
  let fallbackTimer: ReturnType<typeof setTimeout> | undefined;
  let reconciliation: Promise<string | undefined | void> | undefined;
  let streamConnected = false;
  let handshakeLive = false;
  let hasOpened = false;
  let applyFailurePending = false;
  let applyFailureWithoutCursor = false;
  let applyRecoveryOpenAttempted = false;
  let applyRecoveryOpenPending = false;
  let resolveReady!: () => void;
  const ready = new Promise<void>((resolve) => {
    resolveReady = resolve;
  });
  let readyResolved = false;
  const fallbackDelay = Math.max(1, options.fallbackRefetchMs ?? SSE_FALLBACK_REFETCH_MS);

  const settleReady = () => {
    if (readyResolved) return;
    readyResolved = true;
    resolveReady();
  };

  const delivered = (eventId: string): boolean =>
    eventId !== "" && seenEventIds.has(eventId);

  const markDelivered = (eventId: string) => {
    if (!eventId || seenEventIds.has(eventId)) return;
    seenEventIds.add(eventId);
    seenEventOrder.push(eventId);
    if (seenEventOrder.length > 4096) {
      const expired = seenEventOrder.shift();
      if (expired) seenEventIds.delete(expired);
    }
  };

  const runReconcile = (reason: EventReconcileReason): Promise<string | undefined | void> => {
    if (!options.onReconcile) return Promise.resolve(undefined);
    const task = Promise.resolve(options.onReconcile(reason)).finally(() => {
      if (reconciliation === task) reconciliation = undefined;
    });
    reconciliation = task;
    return task;
  };

  const reconcile = async (
    reason: EventReconcileReason,
    guard?: { version: number; signal: AbortSignal },
  ): Promise<void> => {
    if (!options.onReconcile) return;
    const stale = () =>
      closed || (guard !== undefined && (guard.version !== runVersion || guard.signal.aborted));
    if (reason === "disconnected") {
      const cursor = reconciliation
        ? await reconciliation
        : await runReconcile(reason);
      if (!closed && typeof cursor === "string" && cursor.trim() && !afterCursor) {
        afterCursor = cursor.trim();
      }
      return;
    }
    // Replay boundaries require a fresh recovery taken strictly after the 409.
    while (reconciliation) {
      await reconciliation.catch(() => undefined);
      if (stale()) return;
    }
    if (stale()) return;
    const cursor = await runReconcile(reason);
    if (!stale() && typeof cursor === "string" && cursor.trim()) {
      afterCursor = cursor.trim();
    }
  };

  const stopFallback = () => {
    if (fallbackTimer !== undefined) clearTimeout(fallbackTimer);
    fallbackTimer = undefined;
  };

  const armFallback = () => {
    if (
      closed ||
      streamConnected ||
      !options.onReconcile ||
      fallbackTimer !== undefined
    ) return;
    const runFallback = async () => {
      fallbackTimer = undefined;
      if (closed) return;
      try {
        await reconcile("disconnected");
      } catch (err) {
        if (!closed) options.onError?.(err);
      }
      armFallback();
    };
    // runFallback handles its own rejection.
    fallbackTimer = setTimeout(() => void runFallback(), fallbackDelay);
  };

  const applyEnvelope = (envelope: EventEnvelope) => {
    traceSourceViewDelivery(envelope, "applying");
    const firstEffect = !envelope.event_id || !sideEffects.has(envelope.event_id);
    if (envelope.topic === EVENT_TOPIC.SESSION) {
      const session = envelope.data;
      // An error is independently useful even when its snapshot is superseded.
      if (session.host_error && firstEffect) {
        publishSessionHostError(session.host_error, session.project_id, session.id);
      }
      const revision = envelope.entity_revision;
      // Status can overtake the outbox event carrying the corresponding mode.
      if (
        (session.mode !== undefined || session.started !== undefined) &&
        session.action !== SESSION_EVENT_ACTION.DELETED &&
        sessionModeRevisionWatermarks(revisionContext) === modeRevisions
      ) {
        const projection = takeSessionModeFields(modeRevisions, session, revision);
        if (projection) {
          snapshotReads.invalidate(session.id);
          applyCachedSessionMode(session.id, projection);
          options.storeActions?.applySessionMode(session.id, projection);
        }
      }
      if (revision !== undefined) {
        const previous = sessionRevisions.get(session.id);
        if (previous !== undefined && revision < previous) return;
        sessionRevisions.set(session.id, revision);
      }
      if (session.action === SESSION_EVENT_ACTION.DELETED) confirmDeletedSession(connection, session.id);
      snapshotReads.invalidate(session.id);
    }
    // Turn-clock ticks do not mutate server state; every other event drops running reads.
    if (envelope.topic !== EVENT_TOPIC.TURN_CLOCK) {
      evictSharedReads(connection);
    }
    if (envelope.topic === EVENT_TOPIC.GROUNDING && firstEffect) {
      publishGroundingEventNotice(envelope.data, projectId);
    }
    if (envelope.topic === EVENT_TOPIC.SETTINGS) {
      options.onSettingsEvent?.(envelope.data, envelope.scope);
    }
    if (envelope.topic === EVENT_TOPIC.PROCESS) {
      applyBackgroundProcessEvent(envelope.data);
    }
    if (envelope.topic === EVENT_TOPIC.PREVIEW) {
      applyPreviewEvent(envelope.data);
    }
    if (envelope.topic === EVENT_TOPIC.ARTIFACT && envelope.data.session_id) {
      invalidateInvocationRecordings(envelope.data.session_id);
    }
    if (envelope.topic === EVENT_TOPIC.BOARD) {
      const boardEvent = envelope.data;
      if (!closed) boardCoalescer?.schedule(boardEvent);
      const handler = handlers.board;
      if (handler) handler(boardEvent, envelope.scope);
    } else if (envelope.topic !== EVENT_TOPIC.CLI_OPEN || firstEffect) {
      dispatchTopic(envelope, handlers, options.storeActions, options.appStore, firstEffect);
    }
    if (envelope.topic === EVENT_TOPIC.SESSION && options.storeActions) {
      const session = envelope.data;
      if (envelope.entity_revision !== undefined) {
        options.storeActions.releasePromptSubmissionsThrough(session.id, envelope.entity_revision);
      }
      // An idle revision can precede admission or announce a prompt waiting to start.
      if (options.appStore && session.action !== SESSION_EVENT_ACTION.DELETED && session.status === SESSION_STATUS.IDLE) {
        sweepPendingOnIdle(options.appStore, session.id);
      }
    }
    options.onInvalidate?.(TOPIC_STORE_INVALIDATION[envelope.topic], envelope.scope);
    if (envelope.topic === EVENT_TOPIC.SOURCE_OPERATION && firstEffect) {
      deliverSourceOperationCompletion(connection, envelope.data);
    }
    traceSourceViewDelivery(envelope, "applied");
  };

  // Rendering may coalesce and sort; replay follows the original arrival prefix.
  const deliveryQueue: EventDeliveryQueue = createEventDeliveryQueue(applyEnvelope, {
    onApplied: (envelopes) => {
      for (const envelope of envelopes) {
        markDelivered(envelope.event_id);
        sideEffects.mark(envelope.event_id);
      }
      if (applyFailurePending && !closed) {
        applyFailurePending = false;
        applyFailureWithoutCursor = false;
        applyRecoveryOpenAttempted = false;
        const notifyOpen = applyRecoveryOpenPending;
        applyRecoveryOpenPending = false;
        if (handshakeLive) {
          streamConnected = true;
          hasOpened = true;
          settleReady();
          stopFallback();
          attempt = 0;
          options.storeActions?.setSidecarStatus("connected");
          if (notifyOpen) {
            evictSharedReads(connection);
            options.onOpen?.("reconnect");
          }
        }
      }
    },
    onCheckpoint: (cursor) => { afterCursor = cursor; },
    onApplyError: (err) => reopenAfterFailedApply(err),
  });

  const connectFn =
    options.connect ??
    ((conn, pid, signal, after) =>
      readAuthenticatedSSE(conn, pid, signal, after));

  const established = () =>
    isSidecarEstablished(options.appStore?.state.sidecarStatus ?? "disconnected");

  /** Count one failure, then wait out its backoff before reopening. */
  const backoffBeforeReconnect = async () => {
    attempt += 1;
    options.storeActions?.setSidecarStatus(
      reconnectStatus(attempt, established()),
    );
    const delay = reconnectDelayMs(attempt);
    options.onReconnectAttempt?.(attempt, delay);
    await waitReconnectDelay(delay, wakeDelays);
  };

  const run = async (
    version: number,
    signal: AbortSignal,
    initialOpenReason: EventOpenReason,
  ) => {
    let openReason = initialOpenReason;
    while (!closed && version === runVersion) {
      try {
        if (openReason === "initial") {
          if (!established()) options.storeActions?.setSidecarStatus("connecting");
        } else if (openReason === "reconnect") {
          options.storeActions?.setSidecarStatus(
            reconnectStatus(attempt, established()),
          );
        }
        for await (const msg of connectFn(
          connection,
          projectId,
          signal,
          afterCursor,
        )) {
          if (closed || version !== runVersion) return;
          if (msg.comment !== undefined) {
            if (isHeartbeatComment(`: ${msg.comment}`)) continue;
            if (msg.comment === "connected") {
              if (reconciliation) await reconciliation.catch(() => undefined);
              if (closed || version !== runVersion || signal.aborted) return;
              handshakeLive = true;
              if (applyFailurePending) {
                // Keep backoff, status, and fallback active until replay makes progress;
                // allow one reconnect open per apply-failure cycle regardless of prior
                // transport failures so reconnect-dependent repairs do not deadlock.
                if (!applyRecoveryOpenAttempted) {
                  applyRecoveryOpenAttempted = true;
                  applyRecoveryOpenPending = false;
                  if (openReason === "reconnect") evictSharedReads(connection);
                  options.onOpen?.(openReason);
                  if (applyFailurePending && !closed) {
                    options.storeActions?.setSidecarStatus(
                      reconnectStatus(attempt, established()),
                    );
                  }
                } else {
                  applyRecoveryOpenPending = true;
                }
              } else {
                streamConnected = true;
                hasOpened = true;
                settleReady();
                stopFallback();
                attempt = 0;
                options.storeActions?.setSidecarStatus("connected");
                if (openReason === "reconnect") evictSharedReads(connection);
                options.onOpen?.(openReason);
              }
            }
            continue;
          }
          if (!msg.data) continue;
          const envelope = parseEventEnvelope(msg.data);
          if (!envelope) continue;
          traceSourceViewDelivery(envelope, "received");
          // Replay advances only through the fully applied arrival prefix.
          deliveryQueue.enqueue(envelope, delivered(envelope.event_id));
        }
        if (closed || version !== runVersion) return;
        throw new Error("SSE stream ended");
      } catch (caught) {
        if (closed || version !== runVersion || signal.aborted) return;
        handshakeLive = false;
        streamConnected = false;
        armFallback();
        let err = caught;
        const boundary = replayBoundary(err);
        if (boundary !== undefined && options.onReconcile) {
          try {
            await reconcile("replay_unavailable", { version, signal });
            if (closed || version !== runVersion || signal.aborted) return;
            deliveryQueue.cancel();
            sessionRevisions.clear();
            modeRevisions.clear();
            snapshotReads.clear();
            seenEventIds.clear();
            seenEventOrder.length = 0;
            if (boundary) afterCursor = boundary;
            applyFailurePending = false;
            applyFailureWithoutCursor = false;
            applyRecoveryOpenAttempted = false;
            applyRecoveryOpenPending = false;
            attempt = 0;
            openReason = "reconnect";
            continue;
          } catch (recoveryErr) {
            if (closed || version !== runVersion || signal.aborted) return;
            err = recoveryErr;
          }
        }
        if (closed || version !== runVersion || signal.aborted) return;
        options.onError?.(err);
        openReason = "reconnect";
        await backoffBeforeReconnect();
      }
    }
  };

  const trackStream = (stream: Promise<void>): Promise<void> => {
    streams.add(stream);
    void stream.then(() => streams.delete(stream), () => streams.delete(stream));
    return stream;
  };

  const startRun = (...args: Parameters<typeof run>): Promise<void> =>
    trackStream(run(...args));

  /** Reconnect from the last applied envelope to replay the failed update. */
  function reopenAfterFailedApply(
    err: unknown,
  ): void {
    if (closed) return;
    deliveryQueue.cancel();
    handshakeLive = false;
    streamConnected = false;
    if (!applyFailurePending) {
      applyFailurePending = true;
      applyFailureWithoutCursor = !afterCursor;
      applyRecoveryOpenAttempted = false;
    }
    armFallback();
    options.onError?.(err);
    const version = (runVersion += 1);
    wakeAllDelays();
    controller.abort();
    controller = new AbortController();
    const { signal } = controller;
    void trackStream((async () => {
      await backoffBeforeReconnect();
      if (closed || version !== runVersion) return;
      // Without a committed cursor at failure time, reconnecting cannot replay the failed first event.
      // Reconcile authoritative state before reopening even if a timed fallback set a cursor meanwhile.
      if (applyFailureWithoutCursor && options.onReconcile) {
        try {
          await reconcile("replay_unavailable", { version, signal });
          if (closed || version !== runVersion || signal.aborted) return;
          deliveryQueue.cancel();
          sessionRevisions.clear();
          modeRevisions.clear();
          snapshotReads.clear();
          seenEventIds.clear();
          seenEventOrder.length = 0;
          if (afterCursor) {
            applyFailurePending = false;
            applyFailureWithoutCursor = false;
            applyRecoveryOpenAttempted = false;
            applyRecoveryOpenPending = false;
            attempt = 0;
          }
        } catch (recoveryErr) {
          if (closed || version !== runVersion || signal.aborted) return;
          reopenAfterFailedApply(recoveryErr);
          return;
        }
      }
      await run(version, signal, "reconnect");
    })());
  }

  const restart = (cursor: string) => {
    if (closed || !cursor) return;
    // Do not let an incidental session bootstrap cursor skip over an
    // unapplied event waiting to replay from the committed prefix.
    if (applyFailurePending && !applyFailureWithoutCursor) return;
    // Apply buffered events before replacing the stream.
    const beforeFlush = runVersion;
    deliveryQueue.flush();
    if (beforeFlush !== runVersion) return;
    afterCursor = cursor;
    sessionRevisions.clear();
    modeRevisions.clear();
    seenEventIds.clear();
    seenEventOrder.length = 0;
    applyFailurePending = false;
    applyFailureWithoutCursor = false;
    applyRecoveryOpenAttempted = false;
    applyRecoveryOpenPending = false;
    attempt = 0;
    runVersion += 1;
    wakeAllDelays();
    controller.abort();
    controller = new AbortController();
    handshakeLive = false;
    streamConnected = false;
    armFallback();
    // Bootstrap can replace the stream before its first connected comment.
    void startRun(runVersion, controller.signal, hasOpened ? "resume" : "initial");
  };

  armFallback();
  void startRun(runVersion, controller.signal, "initial");

  return {
    url,
    ready,
    wakeReconnect: () => {
      attempt = 0;
      wakeAllDelays();
    },
    resumeAfter: restart,
    close: () => {
      closed = true;
      settleReady();
      stopFallback();
      wakeAllDelays();
      deliveryQueue.flush();
      boardCoalescer?.cancel();
      controller.abort();
      return Promise.allSettled([...streams]).then(() => undefined);
    },
  };
}
