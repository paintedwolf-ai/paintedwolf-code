import type { SourceFileVersion } from "../../api/types.ts";
import { focusedRestoreHunk } from "../../components/source/annotations/line-gutter.ts";
import { editorScopeDiffOriginal } from "../../components/source/diff/scope-diff.ts";
import type { FileHistoryCommit } from "../history/file-history-model.ts";
import { applyFileUndos, type FileMutationOutcome, type FileUndo } from "../commands/file-mutations.ts";
import { rejectHunkInFile, revertFileToBaseline } from "../history/file-revert.ts";
import { showFileUndoToast } from "../history/file-undo-toast.ts";
import { listedRestoreDisabledReason, restoreListedCommit, restoreRetainedVersion, versionRestoreDisabledReason } from "../history/file-version-restore.ts";
import { type FileVersionView } from "../history/file-version.ts";
import { getFilesEditorView } from "../editor/files-editor-host.ts";
import type { DiffLineHunk } from "../review/line-diff.ts";
import { isComposedBufferKind } from "../documents/project-files-buffer-kind.ts";
import { type FileBuffer } from "../documents/files-buffer-state.ts";
import { isOutsideRoot } from "../source/outside-namespace.ts";
import {
  activeProjectWorktreeIds,
  bufferCheckoutWorktreeId,
  singleCheckoutWorktreeId,
  workspaceRootCheckout,
} from "../source/files-checkout-scope.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import { resolvedScope, scopeBaseline, scopeComparisonTarget, scopeEffectFor, scopeSessionId } from "../tree/scope-resolution.ts";
import type { FileVersionHistory } from "./file-version.ts";
import type { FilesScope } from "../components/files-scope.ts";
import { reportSurfaceFailure, type SurfaceFailureCopy } from "../../notices/surface-failure.ts";

export const FILE_REVERT_FAILURE: SurfaceFailureCopy = {
  code: "files_revert_failed",
  title: "Could not revert the file",
  suggestedAction: "Refresh the comparison and try again.",
};

export function revertFailureMessage(error: unknown): string {
  if (typeof error === "string" && error.trim()) return error.trim();
  if (error instanceof Error && error.message.trim()) return error.message.trim();
  return "Could not revert the file.";
}

type RestorationDependencies = Pick<FilesScope, "projectId" | "client" | "sourceSessionId" | "activeBuffer" |
  "setSaveError" | "reloadBuffer" | "refreshScopeMarks"> & {
  versionHistoryForBuffer: (buffer: FileBuffer) => FileVersionHistory;
  restoringVersion: () => boolean;
  setRestoringVersion: (value: boolean) => void;
  returnToCurrent: (key: FileBufferKey) => void;
};

export function createFileRestoration({ projectId, client, sourceSessionId, activeBuffer,
  versionHistoryForBuffer, restoringVersion, setRestoringVersion, setSaveError,
  returnToCurrent, reloadBuffer, refreshScopeMarks }: RestorationDependencies) {
  const notifyUndo = (label: string, undo: FileUndo | undefined, pid = projectId()) => {
    if (!undo) return;
    showFileUndoToast({ projectId: pid, label, undo: [undo] });
  };

  const reportRevertFailure = (pid: string, message: string, cause?: unknown) => {
    setSaveError(message);
    reportSurfaceFailure(FILE_REVERT_FAILURE, cause ?? message, pid, message);
  };

  const runFileRevert = async (rootId: string, path: string, origin: "tree" | "review" | FileBuffer) => {
    const c = client();
    if (!c) return;
    const pid = projectId();
    try {
      const baseline = scopeBaseline(pid);
      if (!baseline) {
        reportRevertFailure(pid, "Choose a comparison to revert against.");
        return;
      }
      const displayed = workspaceRootCheckout(pid, rootId);
      const destination = typeof origin === "string" ? displayed?.worktreeId
        : singleCheckoutWorktreeId(bufferCheckoutWorktreeId(pid, origin));
      const sessionId = scopeSessionId(pid);
      const original = resolvedScope(pid).reviewRoots?.find(root => root.id === rootId);
      const change = scopeEffectFor(pid, rootId, path);
      const target = scopeComparisonTarget(pid, rootId, path);
      // The review follows its chat. A tree pick or a restored tab can show another checkout.
      const workspace = await c.getSourceWorkspace(pid, sessionId).catch(() => undefined);
      if (client() !== c || projectId() !== pid) return;
      const reviewed = workspace?.roots.find(root => root.id === rootId);
      if (sessionId && (!original || !reviewed || original.path !== reviewed.path || original.checkout !== reviewed.worktree_id)) {
        reportRevertFailure(pid, "Refresh the comparison before reverting. Its checkout could not be verified.");
        return;
      }
      const reviewedId = reviewed?.worktree_id?.trim() || undefined;
      const worktreeId = origin === "review" && baseline === "commit" ? reviewedId : destination;
      const plainFolder = reviewed && displayed && !reviewed.repo_id && !displayed.repoId &&
        !reviewed.branch_id && !displayed.branchId && reviewed.path === displayed.path;
      if (!reviewed || worktreeId === null || (!worktreeId && (!plainFolder || baseline === "commit"))) {
        reportRevertFailure(pid, "Could not determine the checkout to revert.");
        return;
      }
      const matchesReview = worktreeId === reviewedId;
      if (baseline !== "commit" && (!matchesReview || !change?.fileId)) {
        reportRevertFailure(pid, "Switch to this file's checkout to revert against this comparison.");
        return;
      }
      const res = await revertFileToBaseline(c, pid, {
        fileId: matchesReview ? change?.fileId ?? "" : "",
        rootId, path, baseline, sessionId, worktreeId,
        comparisonTarget: matchesReview ? target : { rootId, path, baseline: "commit" },
        tip: matchesReview ? change?.tip : null,
      });
      if (!res.ok) {
        reportRevertFailure(pid, res.conflict ? "Disk changed — review again." : res.error);
        return;
      }
      notifyUndo(res.label, res.undo, pid);
      void refreshScopeMarks();
    } catch (error) {
      reportRevertFailure(pid, revertFailureMessage(error), error);
    }
  };

  const settleVersionRestore = (
    buffer: FileBuffer,
    result: FileMutationOutcome,
  ) => {
    setRestoringVersion(false);
    if (!result.ok) {
      setSaveError(result.conflict ? "Disk changed — reload before restoring a version." : result.error);
      return;
    }
    notifyUndo(result.label, result.undo);
    returnToCurrent(buffer.key);
    reloadBuffer(buffer.key);
    void refreshScopeMarks();
  };

  const runSelectedVersionRestore = async (
    buffer: FileBuffer,
    version: FileVersionView,
  ) => {
    const c = client();
    const history = versionHistoryForBuffer(buffer);
    if (!c || versionRestoreDisabledReason({
      buffer,
      history,
      version,
      restoring: restoringVersion(),
    })) return;
    setRestoringVersion(true);
    setSaveError(null);
    // Commits use object bytes; retained versions use the ledger.
    const result = version.commit
      ? await restoreListedCommit({
          client: c,
          projectId: projectId(),
          sessionId: sourceSessionId(),
          buffer,
          history,
          entry: { commit: version.commit, previousBlobOid: null },
        })
      : await restoreRetainedVersion({
          client: c,
          projectId: projectId(),
          sessionId: sourceSessionId(),
          buffer,
          history,
          versionId: version.versionId,
        });
    settleVersionRestore(buffer, result);
  };

  const runListedRestore = async (
    buffer: FileBuffer,
    row:
      | { kind: "version"; version: SourceFileVersion }
      | { kind: "commit"; entry: FileHistoryCommit },
  ) => {
    const c = client();
    const history = versionHistoryForBuffer(buffer);
    if (!c || listedRestoreDisabledReason({
      buffer,
      history,
      restoring: restoringVersion(),
      row,
    })) return;
    setRestoringVersion(true);
    setSaveError(null);
    const result = row.kind === "version"
      ? await restoreRetainedVersion({
          client: c,
          projectId: projectId(),
          sessionId: sourceSessionId(),
          buffer,
          history,
          versionId: row.version.id,
        })
      : await restoreListedCommit({
          client: c,
          projectId: projectId(),
          sessionId: sourceSessionId(),
          buffer,
          history,
          entry: row.entry,
        });
    settleVersionRestore(buffer, result);
  };

  /** Brings back the retained state a deletion removed. */
  const runDeletedFileRestore = async (buffer: FileBuffer, versionId: string) => {
    const c = client();
    const pid = projectId();
    if (!c || restoringVersion() || isOutsideRoot(pid, buffer.rootId)) return;
    setRestoringVersion(true);
    setSaveError(null);
    const result = await restoreRetainedVersion({
      client: c,
      projectId: projectId(),
      sessionId: sourceSessionId(),
      buffer,
      history: versionHistoryForBuffer(buffer),
      versionId,
    });
    settleVersionRestore(buffer, result);
  };

  const runFileUndo = async (undos: FileUndo[]) => {
    const c = client();
    if (!c) return;
    const res = await applyFileUndos(
      c,
      projectId(),
      undos,
      sourceSessionId(),
    );
    if (!res.ok) {
      setSaveError(res.conflict ? "Disk changed — review again." : res.error);
      return;
    }
    void refreshScopeMarks();
  };

  const runEditorHunkReject = async (hunkArg?: DiffLineHunk) => {
    const c = client();
    const buf = activeBuffer();
    if (!c || !buf || isComposedBufferKind(buf.kind)) return;
    const view = getFilesEditorView(projectId(), buf.key);
    if (!view) return;
    const before = editorScopeDiffOriginal(view.state);
    const hunk = hunkArg ?? focusedRestoreHunk(view);
    if (before == null || !hunk) return;
    const res = await rejectHunkInFile(c, projectId(), {
      rootId: buf.rootId,
      path: buf.path,
      hunk,
      sessionId: sourceSessionId(),
      worktreeId: bufferCheckoutWorktreeId(projectId(), buf, activeProjectWorktreeIds(projectId())),
      before,
      after: view.state.doc.toString(),
      encoding: buf.encoding ?? undefined,
      baseSha256: buf.baseSha256 ?? undefined,
      tip: scopeEffectFor(projectId(), buf.rootId, buf.path)?.tip ?? null,
    });
    if (!res.ok) {
      setSaveError(res.conflict ? "Disk changed — review again." : res.error);
      return;
    }
    notifyUndo(res.label, res.undo);
    void refreshScopeMarks();
  };

  return { runFileRevert, runSelectedVersionRestore, runListedRestore, runDeletedFileRestore, runFileUndo, runEditorHunkReject };
}
