import type {
  BlueprintInfo,
  Checkpoint,
  Message,
  QueueDraft,
  Session,
  TranscriptWindow,
  TurnClock,
  TurnLoad,
  WorkerTask,
  WorkflowCatalog,
  WorkflowRun,
} from "../api/types.ts";
import type { TranscriptRow } from "../chat/transcript/transcript-rows.ts";

export interface SnapshotApplyDraft {
  currentSession: Session | undefined;
  queueDraft: QueueDraft | undefined;
  transcript: TranscriptWindow | undefined;
  messages: Message[];
  transcriptToolCallRows: TranscriptRow[];
  transcriptSessionId: string | undefined;
  transcriptWatermark: string | undefined;
  turnClocks: Record<string, TurnClock>;
  turnLoads: Record<string, TurnLoad>;
  activeWorkflowRun: WorkflowRun | undefined;
  workflowRuns: WorkflowRun[];
  workflowCatalog: WorkflowCatalog | undefined;
  blueprints: BlueprintInfo[];
  pendingCheckpoints: Checkpoint[];
  contextUsage: unknown;
  workers: WorkerTask[];
  workerTranscripts: Record<string, { window: TranscriptWindow; rows: TranscriptRow[]; hydrated: boolean }>;
}

export function applySessionSnapshotToDraft(
  draft: SnapshotApplyDraft,
  params: {
    sessionId: string;
    nextSession: Session | undefined;
    queueDraft: QueueDraft | undefined;
    transcript: TranscriptWindow | undefined;
    messages: Message[];
    transcriptToolCallRows: TranscriptRow[];
    transcriptWatermark: string | undefined;
    turnClocks: Record<string, TurnClock>;
    turnLoads: Record<string, TurnLoad>;
    activeWorkflowRun: WorkflowRun | undefined;
    workflowRuns: WorkflowRun[];
    workflowCatalog: WorkflowCatalog | undefined;
    blueprints: BlueprintInfo[];
    pendingCheckpoints: Checkpoint[];
    workers: WorkerTask[];
    droppedWorkerTranscriptKeys: string[];
    workerTranscriptEntries: readonly (readonly [
      string,
      { window: TranscriptWindow; rows: TranscriptRow[]; hydrated: boolean },
    ])[];
  },
): void {
  draft.currentSession = params.nextSession;
  draft.queueDraft = params.queueDraft;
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
