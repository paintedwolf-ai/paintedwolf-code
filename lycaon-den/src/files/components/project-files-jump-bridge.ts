import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import { projectFilesStateIfPresent } from "../documents/files-buffer-state.ts";
import { linkedCheckoutWorktreeId } from "../source/files-checkout-scope.ts";
/** Session-scoped jump history by project. */

import {
  fileBufferKey,
  parseFileBufferKey,
  retargetPathUnderPath,
} from "./project-files-model.ts";
import {
  createJumpHistory,
  jumpBack,
  jumpForward,
  pushJump,
  retargetJumpHistory,
  type JumpEntry,
  type JumpHistory,
} from "../history/jump-history.ts";

const historyByProject = new Map<string, JumpHistory>();

export function resetProjectJumpHistoryForTests(): void {
  historyByProject.clear();
}

function historyFor(projectId: string): JumpHistory {
  let hist = historyByProject.get(projectId);
  if (!hist) {
    hist = createJumpHistory();
    historyByProject.set(projectId, hist);
  }
  return hist;
}

export function pushProjectJump(
  projectId: string,
  entry: JumpEntry,
  now = Date.now(),
): void {
  const buf = projectFilesStateIfPresent(projectId)?.byKey[entry.bufferKey];
  const enriched: JumpEntry = {
    ...entry,
    ...(entry.worktreeId !== undefined ? {} : buf?.worktreeId ? { worktreeId: buf.worktreeId } : {}),
    ...(entry.branchId !== undefined ? {} : buf?.branchId !== undefined ? { branchId: buf.branchId } : {}),
  };
  historyByProject.set(
    projectId,
    pushJump(historyFor(projectId), enriched, now),
  );
}

export function navigateProjectJumpBack(projectId: string): JumpEntry | null {
  const { hist, entry } = jumpBack(historyFor(projectId));
  historyByProject.set(projectId, hist);
  return entry;
}

export function navigateProjectJumpForward(projectId: string): JumpEntry | null {
  const { hist, entry } = jumpForward(historyFor(projectId));
  historyByProject.set(projectId, hist);
  return entry;
}

/** Retarget jumps after a path move. */
export function retargetProjectJumpHistory(
  projectId: string,
  rootId: string,
  fromPath: string,
  toPath: string,
  toRootId = rootId,
  worktreeId?: string,
  staying: readonly string[] = [],
): void {
  const scopedWorktree = worktreeId?.trim() || undefined;
  const mapEntry = (entry: JumpEntry): JumpEntry | null => {
    if (isWorkerFileBuffer(entry) || linkedCheckoutWorktreeId(entry) !== scopedWorktree) {
      return entry;
    }
    const parsed = parseFileBufferKey(entry.bufferKey);
    let nextKey = entry.bufferKey;
    if (parsed?.kind === "path" && parsed.rootId === rootId && !isWorkerFileBuffer({ jobId: parsed.jobId })) {
      const nextPath = retargetPathUnderPath(parsed.path, fromPath, toPath, staying);
      if (nextPath != null) nextKey = fileBufferKey(toRootId, nextPath, undefined, undefined, entry.branchId);
    }
    if (entry.rootId !== rootId) {
      return { ...entry, bufferKey: nextKey };
    }
    const nextPath = retargetPathUnderPath(entry.path, fromPath, toPath, staying);
    return {
      ...entry,
      bufferKey: nextKey,
      ...(nextPath == null ? {} : { path: nextPath, rootId: toRootId }),
    };
  };
  historyByProject.set(
    projectId,
    retargetJumpHistory(historyFor(projectId), mapEntry),
  );
}
