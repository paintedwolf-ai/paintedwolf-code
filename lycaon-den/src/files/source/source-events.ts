import { invalidateSourceHistory, invalidateSourceQueries } from "./source-invalidation.ts";
import type { SourceChangesEvent } from "../../api/types.ts";
import { SOURCE_WORKSPACE_KIND } from "../../api/vocab.generated.ts";
import { noteReviewLanding } from "../review/review-live.ts";
import { applyBufferSourceChanged, applyBufferSourceResync } from "../documents/buffer-live.ts";
import { markFileBriefingSourceChanged } from "../components/file-briefing-live.ts";
import { requestSourceRefresh } from "./source-refresh.ts";
import { applySourceTreeChanges, requestSourceTreeResync } from "../tree/source-tree-store.ts";
import { requestWalkRefresh } from "../walk/walk-store.ts";
import { refreshWalkPreviews } from "../walk/walk-preview.ts";
import { invalidateTurnDiffs } from "../review/turn-diffs.ts";
import { refreshChatLocations } from "./chat-locations.ts";
import { outsideRootId } from "./outside-namespace.ts";
import { notifyWorkerSourceChanges } from "./worker-workspaces.ts";

/** Routes changes by workspace kind. */
export function applySourceChangesEvent(event: SourceChangesEvent): void {
  const pid = event.project_id.trim();
  if (!pid) return;
  const projectWorkspace = event.workspace_kind === SOURCE_WORKSPACE_KIND.PROJECT;
  const workerWorkspace = event.workspace_kind === SOURCE_WORKSPACE_KIND.WORKER;
  if (projectWorkspace) {
    applySourceTreeChanges(event);
    const scope = { projectId: pid, workspaceId: event.workspace_id };
    invalidateSourceHistory(scope);
    if (event.changes.length > 0 || event.resync || event.git_changed === true) {
      invalidateSourceQueries(scope);
    }
  } else if (workerWorkspace) {
    notifyWorkerSourceChanges(pid, event);
  }
  if (projectWorkspace && event.resync) applyBufferSourceResync(pid);
  for (const change of event.changes) {
    // Branch and address select the matching buffer.
    if (!projectWorkspace || !event.resync) {
      applyBufferSourceChanged(pid, event.workspace_kind, change, event.workspace_id);
    }
    if (!projectWorkspace) continue;
    markFileBriefingSourceChanged(pid, change, event.workspace_id);
    // A worker's overlay write lands nothing; its promotion does.
    noteReviewLanding(pid, change);
  }
  requestWalkRefresh(pid);
  // A running turn's inventory grows; a settled turn re-reads once.
  invalidateTurnDiffs(pid);
  if (event.changes.length === 0) refreshWalkPreviews(pid);
  for (const sessionId of new Set(event.changes.map((change) => change.session_id?.trim()).filter(Boolean))) {
    refreshWalkPreviews(pid, sessionId);
  }
  if (!projectWorkspace) return;
  // A native change can rebind a location even when the path stays the same.
  const outside = outsideRootId(pid);
  if (outside && (event.changes.length === 0 || event.changes.some((change) => change.from_root_id === outside || change.root_id === outside))) {
    refreshChatLocations(pid);
  }
  requestSourceRefresh(pid, { watchCoverage: event.resync });
}

/** Reconcile every source projection through the same path after missed events. */
export function requestSourceProjectionResync(projectId: string): void {
  const pid = projectId.trim();
  if (!pid) return;
  requestSourceTreeResync(pid);
  refreshChatLocations(pid);
  applyBufferSourceResync(pid);
  requestSourceRefresh(pid, { watchCoverage: true });
  requestWalkRefresh(pid);
  refreshWalkPreviews(pid);
  invalidateTurnDiffs(pid);
  invalidateSourceHistory({ projectId: pid });
  invalidateSourceQueries({ projectId: pid });
}
