import type { ActivityEvent } from "../api/types.ts";
import { observeCommandActivity, clearCommandActivities } from "../chat/tool/command-activity-live.ts";
import {
  isStaleIndexingProgress,
  mergeMonotonicIndexingProgress,
  type LeaseIndexingHighWater,
} from "../chat/session/wait-target-activity.ts";
import type { StoreSetter } from "solid-js";
import type { AppState, AppStoreActions, PromptSubmissionHold, SessionActivity } from "./app-state-model.ts";

const MAX_CLOSED_ACTIVITIES_PER_SESSION = 256;

export type SessionActivityTracker = {
  applyEvent: (
    sessionId: string,
    existing: Record<string, ActivityEvent> | undefined,
    event: ActivityEvent,
  ) => Record<string, ActivityEvent> | undefined;
  reconcileBootstrap: (
    sessionId: string,
    existing: Record<string, ActivityEvent> | undefined,
    bootstrapActivities: readonly ActivityEvent[] | undefined,
  ) => Record<string, ActivityEvent> | undefined;
  clearSession: (sessionId: string) => void;
};

export function createSessionActivityTracker(): SessionActivityTracker {
  const closedBySession = new Map<string, Set<string>>();
  // Monotonic high-water tracking is scoped per activity_id (one lease on one
  // root lifetime), never by root_id alone, so root replacement or host restart
  // starts a fresh lifetime with a fresh activity_id cleanly.
  const leaseHighWaterBySession = new Map<string, Map<string, LeaseIndexingHighWater>>();

  const leaseMapFor = (sessionId: string): Map<string, LeaseIndexingHighWater> => {
    let map = leaseHighWaterBySession.get(sessionId);
    if (!map) {
      map = new Map();
      leaseHighWaterBySession.set(sessionId, map);
    }
    return map;
  };

  const mergeIndexing = (
    sessionId: string,
    activityId: string,
    prev: ActivityEvent | undefined,
    incoming: ActivityEvent,
  ): ActivityEvent | undefined => {
    if (!incoming.indexing) return incoming;
    const leaseMap = leaseMapFor(sessionId);
    const highWater = leaseMap.get(activityId);
    if (isStaleIndexingProgress(prev?.indexing, incoming.indexing, highWater)) return undefined;
    const { merged, nextHighWater } = mergeMonotonicIndexingProgress(
      prev?.indexing,
      incoming.indexing,
      highWater,
    );
    leaseMap.set(activityId, nextHighWater);
    return { ...incoming, indexing: merged };
  };

  return {
    applyEvent(sessionId, existing, event) {
      const activityId = event.activity_id?.trim();
      if (!activityId) return existing;
      const activities = { ...(existing ?? {}) };
      if (event.status === "active") {
        if (closedBySession.get(sessionId)?.has(activityId)) {
          return Object.keys(activities).length > 0 ? activities : undefined;
        }
        const merged = mergeIndexing(sessionId, activityId, activities[activityId], event);
        if (!merged) {
          return Object.keys(activities).length > 0 ? activities : undefined;
        }
        activities[activityId] = merged;
      } else {
        let closed = closedBySession.get(sessionId);
        if (!closed) {
          closed = new Set();
          closedBySession.set(sessionId, closed);
        }
        // Duplicate terminal edges are a no-op; rollover evicts only the single oldest entry.
        if (!closed.has(activityId)) {
          if (closed.size >= MAX_CLOSED_ACTIVITIES_PER_SESSION) {
            const oldest = closed.values().next().value;
            if (oldest !== undefined) closed.delete(oldest);
          }
          closed.add(activityId);
        }
        const leaseMap = leaseHighWaterBySession.get(sessionId);
        if (leaseMap) {
          leaseMap.delete(activityId);
          if (leaseMap.size === 0) leaseHighWaterBySession.delete(sessionId);
        }
        delete activities[activityId];
      }
      return Object.keys(activities).length > 0 ? activities : undefined;
    },
    reconcileBootstrap(sessionId, existing, bootstrapActivities) {
      const closed = closedBySession.get(sessionId);
      const next: Record<string, ActivityEvent> = {};
      if (bootstrapActivities?.length) {
        for (const activity of bootstrapActivities) {
          const id = activity.activity_id?.trim();
          if (!id || activity.status !== "active") continue;
          // Reject delayed bootstrap snapshots for leases already closed locally.
          if (closed?.has(id)) continue;
          const prev = existing?.[id];
          const merged = activity.indexing
            ? mergeIndexing(sessionId, id, prev, activity) ?? prev
            : activity;
          if (merged) {
            next[id] = merged;
          }
        }
      }
      // Prune high-water entries for leases absent from the authoritative snapshot.
      const leaseMap = leaseHighWaterBySession.get(sessionId);
      if (leaseMap) {
        for (const id of leaseMap.keys()) {
          if (!(id in next)) leaseMap.delete(id);
        }
        if (leaseMap.size === 0) leaseHighWaterBySession.delete(sessionId);
      }
      return Object.keys(next).length > 0 ? next : undefined;
    },
    clearSession(sessionId) {
      closedBySession.delete(sessionId);
      leaseHighWaterBySession.delete(sessionId);
    },
  };
}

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

export function createSessionActivityActions(
  state: AppState,
  setState: StoreSetter<AppState>,
  tracker: SessionActivityTracker = createSessionActivityTracker(),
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
      tracker.clearSession(id);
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
        if (event.coordinator_loop && foreground) {
          draft.coordinatorLoopProgress = event.coordinator_loop;
        }
        if (event.status === "active") {
          mutateSessionActivity(draft, sessionId, (entry) => {
            entry.llmTurn = {
              callId: event.call_id,
              status: "active",
              provider: event.provider?.trim() || undefined,
              // Missing attempt metadata clears retry state.
              retry: event.attempt
                ? {
                    attempt: event.attempt,
                    maxAttempts: event.max_attempts ?? event.attempt,
                    reason: event.retry_reason,
                    silenceMs: event.silence_ms,
                  }
                : undefined,
              guarded: event.coordinator_loop?.guarded ?? false,
              provisionalHidden:
                event.coordinator_loop?.provisional_hidden ?? false,
            };
          });
        } else if (event.status === "ok") {
          mutateSessionActivity(draft, sessionId, (entry) => {
            if (entry.llmTurn) {
              entry.llmTurn = { ...entry.llmTurn, status: "done" };
            }
          });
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
          mutateSessionActivity(draft, sessionId, (entry) => {
            if (entry.llmTurn) {
              entry.llmTurn = { ...entry.llmTurn, status: "error" };
            }
          });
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
          entry.activities = tracker.applyEvent(sessionId, entry.activities, event);
        });
      });
    },
  };
}
