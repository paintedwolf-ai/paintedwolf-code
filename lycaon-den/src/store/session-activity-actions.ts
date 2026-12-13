import { observeCommandActivity, clearCommandActivities } from "../chat/tool/command-activity-live.ts";
import type { StoreSetter } from "solid-js";
import type { LLMCallEvent } from "../api/types.ts";
import type { AppState, AppStoreActions, LlmTurnActivity, PromptSubmissionHold, SessionActivity } from "./app-state-model.ts";

function heldSubmissions(state: AppState, sessionId: string): readonly PromptSubmissionHold[] {
  return state.sessionActivity[sessionId]?.promptSubmissions ?? [];
}

function updateSubmissions(
  draft: AppState,
  sessionId: string,
  update: (held: readonly PromptSubmissionHold[]) => PromptSubmissionHold[],
): void {
  mutateSessionActivity(draft, sessionId, (entry) => {
    const next = update(entry.promptSubmissions ?? []);
    entry.promptSubmissions = next.length > 0 ? next : undefined;
  });
}

/** Upsert live session activity and remove empty entries. */
export function mutateSessionActivity(
  draft: AppState,
  sessionId: string,
  apply: (entry: SessionActivity) => void,
): void {
  const entry: SessionActivity = { ...draft.sessionActivity[sessionId] };
  apply(entry);
  if (
    !entry.llmTurn &&
    !entry.promptSubmissions?.length &&
    !entry.stopping &&
    Object.keys(entry.activities ?? {}).length === 0
  ) {
    delete draft.sessionActivity[sessionId];
    return;
  }
  draft.sessionActivity[sessionId] = entry;
}

const MAX_TERMINATED_LLM_CALL_IDS = 32;

export interface LlmCallOrderState {
  epoch?: string;
  retiredEpochs: Set<string>;
  highWaterSeq?: number;
  terminatedCallIds: string[];
}

export type LlmCallOrderTracker = Map<string, LlmCallOrderState>;

export function createLlmCallOrderTracker(): LlmCallOrderTracker {
  return new Map();
}

function orderStateFor(tracker: LlmCallOrderTracker, sessionId: string): LlmCallOrderState {
  let state = tracker.get(sessionId);
  if (!state) {
    state = { retiredEpochs: new Set(), terminatedCallIds: [] };
    tracker.set(sessionId, state);
  }
  return state;
}

function rememberTerminatedCallId(order: LlmCallOrderState, callId: string | undefined): void {
  const id = callId?.trim();
  if (!id || order.terminatedCallIds.includes(id)) return;
  order.terminatedCallIds.push(id);
  if (order.terminatedCallIds.length > MAX_TERMINATED_LLM_CALL_IDS) {
    order.terminatedCallIds.splice(0, order.terminatedCallIds.length - MAX_TERMINATED_LLM_CALL_IDS);
  }
}

/** Projects a host LLMCallEvent (live or bootstrap snapshot) into LlmTurnActivity. */
export function projectLlmCallEvent(event: LLMCallEvent): LlmTurnActivity {
  const status =
    event.status === "active"
      ? "active"
      : event.status === "ok"
        ? "done"
        : "error";
  const isActive = status === "active";
  const maxAttempts =
    event.max_attempts && event.max_attempts > 0 ? event.max_attempts : undefined;
  return {
    callId: event.call_id?.trim() || undefined,
    seq: event.seq && event.seq > 0 ? event.seq : undefined,
    status,
    provider: event.provider?.trim() || undefined,
    waitPhase: isActive ? event.wait_phase : undefined,
    startedAt: event.started_at,
    nextRetryAt: isActive ? event.next_retry_at : undefined,
    writes: event.writes,
    scheduledAttempt: isActive ? event.scheduled_attempt : undefined,
    terminalCause: isActive ? undefined : event.terminal_cause,
    uncertainDelivery: isActive ? undefined : event.uncertain_delivery,
    retry:
      isActive && event.attempt
        ? {
            attempt: event.attempt,
            maxAttempts,
            reason: event.retry_reason,
            silenceMs: event.silence_ms,
          }
        : undefined,
    guarded: event.coordinator_loop?.guarded ?? false,
    provisionalHidden: event.coordinator_loop?.provisional_hidden ?? false,
  };
}

/**
 * Applies a live or snapshot LLMCallEvent onto a session's activity entry,
 * discarding stale/out-of-order deliveries and preventing terminated or
 * replaced calls from being resurrected.
 */
export function applyLlmCallToEntry(
  tracker: LlmCallOrderTracker,
  sessionId: string,
  entry: SessionActivity,
  event: LLMCallEvent,
  fromSnapshot = false,
): boolean {
  const order = orderStateFor(tracker, sessionId);
  const callId = event.call_id?.trim() || undefined;
  const seq = event.seq && event.seq > 0 ? event.seq : undefined;
  const epoch = event.epoch?.trim() || undefined;

  // Live events cannot authorize switching to a different or retired epoch.
  if (epoch) {
    if (order.retiredEpochs.has(epoch)) {
      return false;
    }
    if (order.epoch && epoch !== order.epoch) {
      return false;
    }
    if (!order.epoch) {
      order.epoch = epoch;
    }
  }

  if (callId && order.terminatedCallIds.includes(callId)) {
    return false;
  }
  if (seq !== undefined && order.highWaterSeq !== undefined && seq <= order.highWaterSeq) {
    return false;
  }
  if (fromSnapshot && seq === undefined && order.highWaterSeq !== undefined) {
    return false;
  }

  if (event.status === "active") {
    const prevCallId = entry.llmTurn?.callId?.trim();
    if (prevCallId && callId && prevCallId !== callId) {
      rememberTerminatedCallId(order, prevCallId);
    }
    entry.llmTurn = projectLlmCallEvent(event);
    if (seq !== undefined) order.highWaterSeq = seq;
    return true;
  }

  rememberTerminatedCallId(order, callId);
  if (seq !== undefined) order.highWaterSeq = seq;

  const currentCallId = entry.llmTurn?.callId?.trim();
  if (currentCallId && callId && currentCallId !== callId) {
    return false;
  }
  if (entry.llmTurn) {
    entry.llmTurn = {
      ...entry.llmTurn,
      seq: seq ?? entry.llmTurn.seq,
      status: event.status === "ok" ? "done" : "error",
      waitPhase: undefined,
      nextRetryAt: undefined,
      scheduledAttempt: undefined,
      retry: undefined,
      writes: event.writes ?? entry.llmTurn.writes,
      startedAt: event.started_at ?? entry.llmTurn.startedAt,
      terminalCause: event.terminal_cause,
      uncertainDelivery: event.uncertain_delivery,
    };
  }
  return true;
}

/**
 * Reconciles an authoritative SessionBootstrap LLM call snapshot onto a session.
 * Only authoritative bootstrap responses may transition the publisher epoch (e.g.
 * after a host restart), and retired epochs are never re-entered. Both active
 * and empty snapshots carry an authoritative sequence floor.
 */
export function reconcileBootstrapLlmCall(
  tracker: LlmCallOrderTracker,
  sessionId: string,
  entry: SessionActivity,
  activeCall: LLMCallEvent | undefined,
  sessionBusy: boolean,
  bootstrapSeq?: number,
  bootstrapEpoch?: string,
): void {
  const order = orderStateFor(tracker, sessionId);
  const snapEpoch = bootstrapEpoch?.trim() || activeCall?.epoch?.trim() || undefined;
  const snapSeq =
    bootstrapSeq !== undefined && bootstrapSeq > 0
      ? bootstrapSeq
      : activeCall?.seq && activeCall.seq > 0
        ? activeCall.seq
        : undefined;

  if (snapEpoch) {
    if (order.retiredEpochs.has(snapEpoch)) {
      // Stale bootstrap response from a pre-restart epoch: ignore completely.
      return;
    }
    if (order.epoch && snapEpoch !== order.epoch) {
      // Authoritative host restart: retire old epoch and reset sequence floor.
      order.retiredEpochs.add(order.epoch);
      order.epoch = snapEpoch;
      order.highWaterSeq = undefined;
      order.terminatedCallIds = [];
    } else if (!order.epoch) {
      order.epoch = snapEpoch;
    }
  }

  // Reject stale snapshots captured before events we have already applied.
  if (snapSeq !== undefined && order.highWaterSeq !== undefined && snapSeq < order.highWaterSeq) {
    return;
  }

  if (activeCall && activeCall.status === "active") {
    const callId = activeCall.call_id?.trim() || undefined;
    const callSeq = activeCall.seq && activeCall.seq > 0 ? activeCall.seq : undefined;
    const alreadyTerminated = Boolean(callId && order.terminatedCallIds.includes(callId));
    const floorAdvances =
      snapSeq !== undefined && (order.highWaterSeq === undefined || snapSeq > order.highWaterSeq);
    if (!alreadyTerminated) {
      if (callSeq === undefined || order.highWaterSeq === undefined || callSeq > order.highWaterSeq || floorAdvances) {
        const prevCallId = entry.llmTurn?.callId?.trim();
        if (prevCallId && callId && prevCallId !== callId) {
          rememberTerminatedCallId(order, prevCallId);
        }
        entry.llmTurn = projectLlmCallEvent(activeCall);
      }
    }
    const nextFloor = Math.max(order.highWaterSeq ?? 0, callSeq ?? 0, snapSeq ?? 0);
    if (nextFloor > 0) order.highWaterSeq = nextFloor;
    return;
  }

  // Empty snapshot (no active call): only clear if not behind live state.
  if (snapSeq === undefined && order.highWaterSeq !== undefined && entry.llmTurn?.status === "active") {
    // Unsequenced empty snapshot cannot clobber a sequenced live active call.
    return;
  }
  if (snapSeq !== undefined && (order.highWaterSeq === undefined || snapSeq > order.highWaterSeq)) {
    order.highWaterSeq = snapSeq;
  }
  if (entry.llmTurn?.callId) {
    rememberTerminatedCallId(order, entry.llmTurn.callId);
  }
  if (!sessionBusy || entry.llmTurn) {
    entry.llmTurn = undefined;
  }
}

export function createSessionActivityActions(
  state: AppState,
  setState: StoreSetter<AppState>,
  llmCallOrder: LlmCallOrderTracker = createLlmCallOrderTracker(),
): Pick<AppStoreActions,
  "clearLlmTurn" | "holdPromptSubmission" | "admitPromptSubmission" | "releasePromptSubmissionsThrough" | "releasePromptSubmission" | "setSessionStopping" | "clearSessionActivity" | "addPendingSend" | "patchPendingSend" | "removePendingSends" | "setLLMCallStatus" | "setActivity"> {
  return {
    clearLlmTurn(sessionId) {
      const id = sessionId.trim();
      if (!id) return;
      setState((draft) => {
        if (!draft.sessionActivity[id]) return;
        mutateSessionActivity(draft, id, (entry) => {
          entry.llmTurn = undefined;
        });
      });
    },
    holdPromptSubmission(sessionId, submissionId) {
      const id = sessionId.trim();
      const submission = submissionId.trim();
      if (!id || !submission || heldSubmissions(state, id).some((held) => held.id === submission)) return;
      setState((draft) => {
        updateSubmissions(draft, id, (held) => [...held, { id: submission }]);
      });
    },
    admitPromptSubmission(sessionId, submissionId, revision, appliedRevision) {
      const id = sessionId.trim();
      if (!id || !heldSubmissions(state, id).some((held) => held.id === submissionId)) return;
      const reflected = revision <= 0 || (appliedRevision !== undefined && appliedRevision > revision);
      setState((draft) => {
        updateSubmissions(draft, id, (held) =>
          reflected
            ? held.filter((hold) => hold.id !== submissionId)
            : held.map((hold) => (hold.id === submissionId ? { id: hold.id, revision } : hold)),
        );
      });
    },
    releasePromptSubmissionsThrough(sessionId, revision) {
      const id = sessionId.trim();
      const reflects = (hold: PromptSubmissionHold) => hold.revision !== undefined && hold.revision < revision;
      if (!id || !heldSubmissions(state, id).some(reflects)) return;
      setState((draft) => {
        updateSubmissions(draft, id, (held) => held.filter((hold) => !reflects(hold)));
      });
    },
    releasePromptSubmission(sessionId, submissionId) {
      const id = sessionId.trim();
      if (!id || !heldSubmissions(state, id).some((held) => held.id === submissionId)) return;
      setState((draft) => {
        updateSubmissions(draft, id, (held) => held.filter((hold) => hold.id !== submissionId));
      });
    },
    setSessionStopping(sessionId, stopping) {
      const id = sessionId.trim();
      if (!id) return;
      setState((draft) => {
        mutateSessionActivity(draft, id, (entry) => {
          entry.stopping = stopping || undefined;
        });
      });
    },
    addPendingSend(sessionId, entry) {
      const id = sessionId.trim();
      if (!id || !entry.operationId.trim()) return;
      setState((draft) => {
        draft.pendingSends[id] = [...(draft.pendingSends[id] ?? []), { ...entry, createdAt: Date.now() }];
      });
    },
    patchPendingSend(sessionId, operationId, patch) {
      const id = sessionId.trim();
      if (!id) return;
      setState((draft) => {
        const list = draft.pendingSends[id];
        if (!list) return;
        const idx = list.findIndex((e) => e.operationId === operationId);
        if (idx < 0) return;
        list[idx] = { ...list[idx]!, ...patch };
      });
    },
    removePendingSends(sessionId, operationIds) {
      const id = sessionId.trim();
      if (!id || operationIds.length === 0) return;
      setState((draft) => {
        const list = draft.pendingSends[id];
        if (!list) return;
        const drop = new Set(operationIds);
        const kept = list.filter((e) => !drop.has(e.operationId));
        if (kept.length === list.length) return;
        if (kept.length === 0) delete draft.pendingSends[id];
        else draft.pendingSends[id] = kept;
      });
    },
    clearSessionActivity(sessionId) {
      clearCommandActivities(sessionId);
      const id = sessionId.trim();
      if (!id) return;
      setState((draft) => {
        delete draft.sessionActivity[id];
      });
    },
    setLLMCallStatus(event) {
      const sessionId = event.session_id?.trim();
      if (!sessionId) return;
      setState((draft) => {
        // Background calls do not repaint foreground summaries.
        const foreground = draft.currentSession?.id === sessionId;
        let applied = false;
        mutateSessionActivity(draft, sessionId, (entry) => {
          applied = applyLlmCallToEntry(llmCallOrder, sessionId, entry, event, false);
        });
        if (!applied) return;
        if (event.status === "active" && event.coordinator_loop && foreground) {
          draft.coordinatorLoopProgress = event.coordinator_loop;
        } else if (event.status === "ok") {
          if (event.coordinator_loop && foreground) {
            draft.coordinatorLoopProgress = event.coordinator_loop;
          }
          // The latest prompt updates foreground context occupancy.
          if (event.tokens?.prompt && foreground) {
            draft.contextUsage = {
              prompt: event.tokens.prompt,
              window: event.tokens.context_window ?? 0,
              compactionThreshold: event.tokens.compaction_threshold ?? 0,
            };
          }
        } else if (event.status === "error") {
          if (event.coordinator_loop && foreground) {
            draft.coordinatorLoopProgress = undefined;
          }
        }
      });
    },
    setActivity(event) {
      observeCommandActivity(event);
      const sessionId = event.session_id?.trim();
      const activityId = event.activity_id?.trim();
      if (!sessionId || !activityId) return;
      setState((draft) => {
        mutateSessionActivity(draft, sessionId, (entry) => {
          const activities = { ...(entry.activities ?? {}) };
          if (event.status === "active") {
            activities[activityId] = event;
          } else {
            delete activities[activityId];
          }
          entry.activities =
            Object.keys(activities).length > 0 ? activities : undefined;
        });
      });
    },
  };
}
