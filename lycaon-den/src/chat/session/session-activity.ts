import type { ActivityEvent, WorkerTask } from "../../api/types.ts";
import { isWorkerStatusExecuting } from "../../api/vocab-groups.generated.ts";
import type { AppStore, LlmTurnActivity, SessionActivity } from "../../store/app-state-model.ts";
import { SESSION_STATUS } from "../../api/vocab.generated.ts";

const ACTIVITY_LEASE_IS_LIVE = {
  preparing_context: true,
  running_tool: true,
  starting_workflow: true,
  awaiting_wake: false,
  deciding: true,
  indexing_credentials: true,
} as const satisfies Record<ActivityEvent["kind"], boolean>;

export function isWorkerTaskActive(
  status: WorkerTask["status"] | undefined,
): boolean {
  return isWorkerStatusExecuting(status);
}

export function sessionActivityFor(
  appStore: AppStore,
  sessionId: string,
): SessionActivity {
  return appStore.state.sessionActivity[sessionId] ?? {};
}

export function llmTurnFor(
  appStore: AppStore,
  sessionId: string,
): LlmTurnActivity | undefined {
  return sessionActivityFor(appStore, sessionId).llmTurn;
}

/** True while a prompt this client sent is not yet reflected in session state. */
export function hasPromptInFlight(activity: SessionActivity | undefined): boolean {
  return (activity?.promptSubmissions?.length ?? 0) > 0;
}

/** True while no turn runs and a prompt from any client waits to start. */
export function isPromptStarting(appStore: AppStore, sessionId: string): boolean {
  const session = appStore.state.currentSession;
  const current = session?.id === sessionId;
  if (current && session.status === SESSION_STATUS.BUSY) return false;
  return hasPromptInFlight(sessionActivityFor(appStore, sessionId)) ||
    (current && session.prompt_pending === true);
}

/** True while this session's turn, prompts, activities, or workers are live. */
export function isChatActivityLive(appStore: AppStore, sessionId: string): boolean {
  const state = appStore.state;
  const activity = sessionActivityFor(appStore, sessionId);
  return (
    activity.stopping === true ||
    hasPromptInFlight(activity) ||
    activity.llmTurn?.status === "active" ||
    Object.keys(activity.activities ?? {}).length > 0 ||
    (state.currentSession?.id === sessionId &&
      (state.currentSession.status === SESSION_STATUS.BUSY || state.currentSession.prompt_pending === true)) ||
    state.workers.some(
      (w) => w.parent_session_id === sessionId && isWorkerTaskActive(w.status),
    )
  );
}

/** Silent wake leases leave notice-rail announcements enabled. */
export function isAnySessionActivityLive(appStore: AppStore): boolean {
  return Object.values(appStore.state.sessionActivity).some(
    (activity) =>
      activity.stopping === true ||
      hasPromptInFlight(activity) ||
      activity.llmTurn?.status === "active" ||
      Object.values(activity.activities ?? {}).some(
        (lease) => ACTIVITY_LEASE_IS_LIVE[lease.kind],
      ),
  );
}
