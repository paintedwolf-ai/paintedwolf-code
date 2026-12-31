import { unloaded } from "./load-state.ts";
import type { AppState } from "./app-state-model.ts";

/**
 * What each part of the app state describes.
 * - window: this window, whichever project is open
 * - keyed: entries that each name the chat or worker they belong to
 * - chat: the open chat; opening another chat replaces it
 * - project: the open chat's project; entering another project empties it
 */
export const APP_STATE_SCOPE = {
  currentSession: "chat",
  sessionViewEpoch: "window",
  messages: "chat",
  transcriptToolCallRows: "chat",
  transcript: "chat",
  transcriptSessionId: "chat",
  transcriptWatermark: "chat",
  turnClocks: "chat",
  turnLoads: "chat",
  chatHydrationBuffer: "chat",
  blueprints: "project",
  workers: "keyed",
  workerEventEpochs: "keyed",
  workerTranscripts: "keyed",
  pendingCheckpoints: "chat",
  checkpointEventEpoch: "chat",
  board: "chat",
  boardLoad: "chat",
  boardEventEpoch: "chat",
  workflowEventEpoch: "chat",
  findings: "chat",
  progress: "chat",
  turnClock: "chat",
  stateProjectId: "project",
  gitStatus: "project",
  gitRepos: "project",
  gitActiveRepoId: "project",
  gitScopePin: "project",
  gitWorktreeTargets: "keyed",
  gitWorktreeTargetVersions: "keyed",
  gitWorktreeEpoch: "window",
  queueDraft: "chat",
  queueDrafts: "keyed",
  latestCodeScan: "project",
  activeWorkflowRun: "chat",
  workflowRuns: "chat",
  workflowCatalog: "project",
  sessionActivity: "keyed",
  pendingSends: "keyed",
  contextUsage: "chat",
  coordinatorLoopProgress: "chat",
  coordinatorRunContext: "chat",
  sidecarStatus: "window",
  isLoading: "window",
  chatHydrationLock: "chat",
  verifyDetectRevision: "window",
  extensionsRevision: "window",
  approvalsRevision: "window",
  modelPolicyRevision: "window",
  projectTrustRevision: "window",
  reviewSettingsRevision: "window",
} as const satisfies Record<keyof AppState, "window" | "keyed" | "chat" | "project">;

type ProjectField = {
  [K in keyof AppState]-?: (typeof APP_STATE_SCOPE)[K] extends "project" ? K : never;
}[keyof AppState];

type ProjectState = {
  [K in ProjectField]-?: Pick<AppState, K> extends Required<Pick<AppState, K>> ? AppState[K] : AppState[K] | undefined;
};

/** The project fields as they are before anything was read; the type demands every one. */
export function emptyProjectState(): ProjectState {
  return {
    stateProjectId: undefined,
    gitStatus: unloaded(),
    gitRepos: undefined,
    gitActiveRepoId: undefined,
    gitScopePin: undefined,
    latestCodeScan: undefined,
    workflowCatalog: [],
    blueprints: [],
  };
}

/** Project state never outlives its project, whichever way the next chat is opened. */
export function enterProject(draft: AppState, projectId: string | undefined): void {
  const pid = projectId?.trim();
  if (!pid || draft.stateProjectId === pid) return;
  if (draft.stateProjectId) Object.assign(draft, emptyProjectState());
  draft.stateProjectId = pid;
}

/** The one way a chat becomes the current one, so its project is always entered. */
export function setDraftSession(draft: AppState, session: AppState["currentSession"]): void {
  enterProject(draft, session?.project_id);
  draft.currentSession = session;
}
