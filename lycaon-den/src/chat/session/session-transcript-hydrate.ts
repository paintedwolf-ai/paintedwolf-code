import type { LycaonClient } from "../../api/client.ts";
import { captureBackendReadGuard } from "../../api/session-snapshot-refresh.ts";
import type { Project, SessionTranscriptPage } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { reconcilePendingOnBaseline } from "../send/pending-sends.ts";
import { syncWorkersFromSessionTranscript } from "../worker/workers-model.ts";
import {
  fetchWorkflowStateResult,
  mergeWorkflowRunsFromMessages,
} from "../workflow/workflow-actions.ts";
import { spanFromWireBounds } from "../transcript/layout/transcript-window.ts";
import { noteTranscriptAnnouncementBaseline } from "../transcript/presentation/transcript-live-announcement.ts";

/** Install a transcript and its workflow state atomically, unless a newer read took over meanwhile. */
export async function applySessionTranscriptSnapshot(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  transcript: SessionTranscriptPage,
  projects: readonly Project[],
  shouldApply: () => boolean = () => true,
): Promise<void> {
  const epoch = appStore.state.sessionViewEpoch;
  const workflowEpoch = appStore.state.workflowEventEpoch;
  const isSameBackend = captureBackendReadGuard(appStore);
  const { snapshot: workflow, catalogLoaded, catalogRead } = await fetchWorkflowStateResult(
    appStore,
    client,
    sessionId,
    projectDir,
    projects,
  );
  // The fresh workflow snapshot wins revision conflicts.
  const authoritativeRuns = new Map(
    [
      ...workflow.workflowRuns,
      ...(workflow.activeWorkflowRun ? [workflow.activeWorkflowRun] : []),
    ].map((run) => [run.id, run]),
  );
  const mergedRuns = await mergeWorkflowRunsFromMessages(
    client,
    transcript.messages,
    [...authoritativeRuns.values()],
  );
  if (
    !shouldApply() ||
    !isSameBackend() ||
    appStore.state.currentSession?.id?.trim() !== sessionId.trim() ||
    appStore.state.sessionViewEpoch !== epoch
  ) {
    return;
  }
  const applyCatalog = catalogLoaded && !!catalogRead?.isFresh(epoch);
  if (appStore.state.workflowEventEpoch === workflowEpoch) {
    const workflowCatalog = applyCatalog
      ? workflow.workflowCatalog
      : appStore.state.workflowCatalog;
    if (applyCatalog && catalogRead) catalogRead.commit(epoch);
    appStore.actions.setWorkflowState(sessionId, epoch, {
      activeWorkflowRun: workflow.activeWorkflowRun,
      workflowRuns: mergedRuns,
      workflowCatalog,
      blueprints: workflow.blueprints,
    });
  } else if (applyCatalog && catalogRead) {
    // Streamed run/board events bump workflowEventEpoch but never carry the
    // workflow catalog; commit the fresh catalog so launcher/picker do not stall empty.
    catalogRead.commit(epoch);
    appStore.actions.setWorkflowCatalog(sessionId, epoch, workflow.workflowCatalog);
  }
  appStore.actions.installTranscriptBaseline(
    sessionId,
    transcript.messages,
    transcript.watermark,
    {
      hasMoreBefore: Boolean(transcript.before_cursor),
      hasMoreAfter: Boolean(transcript.after_cursor),
      bounds: spanFromWireBounds(transcript.ord_bounds),
      turnClocks: Object.values(transcript.turn_clocks),
      turnLoads: Object.values(transcript.turn_loads).flat(),
    },
  );
  noteTranscriptAnnouncementBaseline(sessionId, appStore.state.messages);
  syncWorkersFromSessionTranscript(appStore, sessionId, transcript.messages);
  // Preserve an active model call installed by SessionBootstrap.active_llm_call
  // or live events; only clear stale terminal llmTurn state on hydration.
  if (appStore.state.sessionActivity[sessionId]?.llmTurn?.status !== "active") {
    appStore.actions.clearLlmTurn(sessionId);
  }
  // Baseline rows reconcile echoes missed while disconnected.
  reconcilePendingOnBaseline(appStore, sessionId);
}
