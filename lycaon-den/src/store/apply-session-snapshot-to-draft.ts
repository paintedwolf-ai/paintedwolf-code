import type { AppState } from "./app-state-model.ts";
import { enterGitProject } from "./git-cache-actions.ts";

export function applySessionSnapshotToDraft(
  draft: AppState,
  params: {
    sessionId: string;
    nextSession: AppState["currentSession"];
    queueDraft: AppState["queueDraft"];
    transcript: AppState["transcript"];
    messages: AppState["messages"];
    transcriptToolCallRows: AppState["transcriptToolCallRows"];
    transcriptWatermark: AppState["transcriptWatermark"];
    turnClocks: AppState["turnClocks"];
    turnLoads: AppState["turnLoads"];
    activeWorkflowRun: AppState["activeWorkflowRun"];
    workflowRuns: AppState["workflowRuns"];
    workflowCatalog: AppState["workflowCatalog"];
    blueprints: AppState["blueprints"];
    pendingCheckpoints: AppState["pendingCheckpoints"];
    workers: AppState["workers"];
    droppedWorkerTranscriptKeys: string[];
    workerTranscriptEntries: readonly (readonly [string, AppState["workerTranscripts"][string]])[];
  },
): void {
  enterGitProject(draft, params.nextSession?.project_id);
  draft.currentSession = params.nextSession;
  draft.queueDraft = params.queueDraft;
  if (params.queueDraft) draft.queueDrafts[params.sessionId] = params.queueDraft;
  draft.transcript = params.transcript;
  draft.messages = params.messages;
  draft.transcriptToolCallRows = params.transcriptToolCallRows;
  draft.transcriptSessionId = params.sessionId;
  draft.transcriptWatermark = params.transcriptWatermark;
  draft.turnClocks = params.turnClocks;
  draft.turnLoads = params.turnLoads;
  draft.activeWorkflowRun = params.activeWorkflowRun;
  draft.workflowRuns = params.workflowRuns;
  draft.workflowCatalog = params.workflowCatalog;
  draft.blueprints = params.blueprints;
  draft.pendingCheckpoints = params.pendingCheckpoints;
  // Cached snapshots do not replace live activity.
  draft.contextUsage = undefined;
  const rest = draft.workers.filter(
    (w) => w.parent_session_id?.trim() !== params.sessionId,
  );
  draft.workers = [...rest, ...params.workers];
  for (const key of params.droppedWorkerTranscriptKeys) {
    delete draft.workerTranscripts[key];
  }
  // Restored runs hydrate again; the snapshot may predate their newest rows.
  for (const [id, entry] of params.workerTranscriptEntries) {
    draft.workerTranscripts[id] = entry;
  }
}
