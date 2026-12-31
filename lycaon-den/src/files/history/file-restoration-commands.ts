import type { SourceFileVersion, SourceWorkspaceRoot } from "../../api/types.ts";
import { focusedRestoreHunk } from "../../components/source/annotations/line-gutter.ts";
import {
  editorScopeDiffCheckout,
  editorScopeDiffOriginal,
  sameScopeComparisonCheckout,
} from "../../components/source/diff/scope-diff.ts";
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
  bufferCheckoutWorktreeId,
  singleCheckoutWorktreeId,
  workspaceRootCheckout,
} from "../source/files-checkout-scope.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import {
  resolvedScope,
  scopeBaseline,
  scopeComparisonTarget,
  scopeEffectFor,
  scopeSessionId,
  type ReviewRootSnapshot,
} from "../tree/scope-resolution.ts";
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

  const reviewRootMatchesWorkspace = (
    original: ReviewRootSnapshot | undefined,
    reviewed: SourceWorkspaceRoot | undefined,
  ): boolean =>
    Boolean(
      original &&
      reviewed &&
      original.path === reviewed.path &&
      (original.checkout?.trim() || undefined) === (reviewed.worktree_id?.trim() || undefined),
    );

  const readFileRevertSnapshot = (rootId: string, path: string, origin: "tree" | "review" | FileBuffer) => {
    const c = client();
    if (!c) return null;
    const pid = projectId();
    const baseline = scopeBaseline(pid);
    if (!baseline) return { kind: "no-baseline" as const, projectId: pid };
    const displayed = workspaceRootCheckout(pid, rootId);
    const destination = typeof origin === "string" ? displayed?.worktreeId
      : singleCheckoutWorktreeId(bufferCheckoutWorktreeId(pid, origin));
    const sessionId = scopeSessionId(pid);
    const original = resolvedScope(pid).reviewRoots?.find((root) => root.id === rootId);
    const change = scopeEffectFor(pid, rootId, path);
    const target = scopeComparisonTarget(pid, rootId, path);
    return {
      kind: "ready" as const,
      client: c,
      projectId: pid,
      baseline,
      displayed,
      destination,
      sessionId,
      original,
      change,
      target,
    };
  };

  type FileRevertSnapshot = Extract<ReturnType<typeof readFileRevertSnapshot>, { kind: "ready" }>;

  const isSameFileRevertSnapshot = (a: FileRevertSnapshot, b: FileRevertSnapshot): boolean =>
    a.client === b.client &&
    a.projectId === b.projectId &&
    a.baseline === b.baseline &&
    a.sessionId === b.sessionId &&
    a.destination === b.destination &&
    a.displayed?.path === b.displayed?.path &&
    a.displayed?.worktreeId === b.displayed?.worktreeId &&
    a.original?.path === b.original?.path &&
    a.original?.checkout === b.original?.checkout &&
    a.change?.fileId === b.change?.fileId &&
    JSON.stringify(a.target) === JSON.stringify(b.target);

  const runFileRevert = async (rootId: string, path: string, origin: "tree" | "review" | FileBuffer) => {
    const initial = readFileRevertSnapshot(rootId, path, origin);
    if (!initial) return;
    if (initial.kind === "no-baseline") {
      reportRevertFailure(initial.projectId, "Choose a comparison to revert against.");
      return;
    }
    try {
      // The review follows its chat. A tree pick or a restored tab can show another checkout.
      const workspace = await initial.client
        .getSourceWorkspace(initial.projectId, initial.sessionId)
        .catch(() => undefined);
      const current = readFileRevertSnapshot(rootId, path, origin);
      if (!current || current.kind !== "ready" || !isSameFileRevertSnapshot(initial, current)) {
        if (client() === initial.client && projectId() === initial.projectId) {
          reportRevertFailure(initial.projectId, "The active comparison changed before reverting. Try again.");
        }
        return;
      }
      const reviewed = workspace?.roots.find((root) => root.id === rootId);
      if (initial.sessionId && !reviewRootMatchesWorkspace(initial.original, reviewed)) {
        reportRevertFailure(initial.projectId, "Refresh the comparison before reverting. Its checkout could not be verified.");
        return;
      }
      const reviewedId = reviewed?.worktree_id?.trim() || undefined;
      const worktreeId = origin === "review" && initial.baseline === "commit" ? reviewedId : initial.destination;
      const plainFolder = reviewed && initial.displayed && !reviewed.repo_id && !initial.displayed.repoId &&
        !reviewed.branch_id && !initial.displayed.branchId && reviewed.path === initial.displayed.path;
      if (!reviewed || worktreeId === null || (!worktreeId && (!plainFolder || initial.baseline === "commit"))) {
        reportRevertFailure(initial.projectId, "Could not determine the checkout to revert.");
        return;
      }
      const matchesReview = worktreeId === reviewedId;
      if (initial.baseline !== "commit" && (!matchesReview || !initial.change?.fileId)) {
        reportRevertFailure(initial.projectId, "Switch to this file's checkout to revert against this comparison.");
        return;
      }
      const res = await revertFileToBaseline(initial.client, initial.projectId, {
        fileId: matchesReview ? initial.change?.fileId ?? "" : "",
        rootId, path, baseline: initial.baseline, sessionId: initial.sessionId,
        checkout: worktreeId ? { worktreeId } : { checkoutTarget: "project" },
        comparisonTarget: matchesReview ? initial.target : { rootId, path, baseline: "commit" },
        tip: matchesReview ? initial.change?.tip : null,
      });
      if (!res.ok) {
        reportRevertFailure(initial.projectId, res.conflict ? "Disk changed — review again." : res.error);
        return;
      }
      notifyUndo(res.label, res.undo, initial.projectId);
      void refreshScopeMarks();
    } catch (error) {
      reportRevertFailure(initial.projectId, revertFailureMessage(error), error);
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
    const pid = projectId();
    const history = versionHistoryForBuffer(buffer);
    if (!c || versionRestoreDisabledReason({
      projectId: pid,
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
    const pid = projectId();
    const history = versionHistoryForBuffer(buffer);
    if (!c || listedRestoreDisabledReason({
      projectId: pid,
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

  const readHunkRejectSnapshot = () => {
    const c = client();
    const buf = activeBuffer();
    if (!c || !buf || isComposedBufferKind(buf.kind)) return null;
    const pid = projectId();
    const view = getFilesEditorView(pid, buf.key);
    if (!view) return null;
    const before = editorScopeDiffOriginal(view.state);
    const readCheckout = editorScopeDiffCheckout(view.state);
    if (before == null) return null;
    const destination = singleCheckoutWorktreeId(bufferCheckoutWorktreeId(pid, buf));
    const displayed = workspaceRootCheckout(pid, buf.rootId);
    return {
      client: c,
      projectId: pid,
      bufferKey: buf.key,
      rootId: buf.rootId,
      path: buf.path,
      branchId: buf.branchId,
      baseSha256: buf.baseSha256 ?? "",
      encoding: buf.encoding ?? undefined,
      view,
      before,
      readCheckout,
      doc: view.state.doc.toString(),
      destination,
      displayedPath: displayed?.path,
      displayedRepoId: displayed?.repoId,
      displayedBranchId: displayed?.branchId,
      displayedWorktreeId: displayed?.worktreeId,
    };
  };

  type HunkRejectSnapshot = NonNullable<ReturnType<typeof readHunkRejectSnapshot>>;

  const isSameHunkRejectSnapshot = (a: HunkRejectSnapshot, b: HunkRejectSnapshot): boolean =>
    a.client === b.client &&
    a.projectId === b.projectId &&
    a.bufferKey === b.bufferKey &&
    a.rootId === b.rootId &&
    a.path === b.path &&
    a.branchId === b.branchId &&
    a.baseSha256 === b.baseSha256 &&
    a.encoding === b.encoding &&
    a.view === b.view &&
    a.before === b.before &&
    sameScopeComparisonCheckout(a.readCheckout, b.readCheckout) &&
    a.doc === b.doc &&
    a.destination === b.destination &&
    a.displayedPath === b.displayedPath &&
    a.displayedRepoId === b.displayedRepoId &&
    a.displayedBranchId === b.displayedBranchId &&
    a.displayedWorktreeId === b.displayedWorktreeId;

  const destinationMatchesCheckout = (snap: HunkRejectSnapshot): boolean => {
    const readCheckout = snap.readCheckout;
    if (!readCheckout || readCheckout.kind === "unknown") return false;
    if (readCheckout.kind === "worktree") {
      return snap.destination === readCheckout.worktreeId;
    }
    if (snap.destination !== undefined || (snap.branchId !== undefined && snap.branchId !== "")) {
      return false;
    }
    if (readCheckout.kind === "main-checkout") {
      return Boolean(
        !snap.displayedWorktreeId &&
        !snap.displayedBranchId &&
        snap.displayedRepoId === readCheckout.repoId &&
        snap.displayedPath === readCheckout.path,
      );
    }
    return Boolean(
      !snap.displayedRepoId &&
      !snap.displayedBranchId &&
      !snap.displayedWorktreeId &&
      snap.displayedPath === readCheckout.path,
    );
  };

  const runEditorHunkReject = async (hunkArg?: DiffLineHunk) => {
    const initial = readHunkRejectSnapshot();
    if (!initial) return;
    const hunk = hunkArg ?? focusedRestoreHunk(initial.view);
    if (!hunk) return;
    const readCheckout = initial.readCheckout;
    if (!readCheckout || readCheckout.kind === "unknown") {
      setSaveError("Could not determine the checkout to reject this change.");
      return;
    }
    if (!destinationMatchesCheckout(initial)) {
      setSaveError(
        readCheckout.kind === "worktree"
          ? "Switch to this file's checkout to reject this change."
          : "Could not determine the checkout to reject this change.",
      );
      return;
    }
    if (readCheckout.sessionId) {
      const workspace = await initial.client
        .getSourceWorkspace(initial.projectId, readCheckout.sessionId)
        .catch(() => undefined);
      const current = readHunkRejectSnapshot();
      if (!current || !isSameHunkRejectSnapshot(initial, current) || !destinationMatchesCheckout(current)) {
        setSaveError("The active editor or comparison changed before rejecting. Try again.");
        return;
      }
      const reviewed = workspace?.roots.find((root) => root.id === initial.rootId);
      const valid = readCheckout.kind === "worktree"
        ? Boolean(
            reviewed &&
            (reviewed.worktree_id?.trim() || undefined) === readCheckout.worktreeId &&
            (!readCheckout.rootPath || reviewed.path === readCheckout.rootPath),
          )
        : readCheckout.kind === "main-checkout"
          ? Boolean(
              reviewed &&
              !reviewed.worktree_id &&
              !reviewed.branch_id &&
              reviewed.repo_id === readCheckout.repoId &&
              reviewed.path === readCheckout.path,
            )
          : Boolean(
              reviewed &&
              !reviewed.repo_id &&
              !reviewed.branch_id &&
              !reviewed.worktree_id &&
              reviewed.path === readCheckout.path,
            );
      if (!valid) {
        setSaveError("Refresh the comparison before rejecting. Its checkout could not be verified.");
        return;
      }
    }
    const res = await rejectHunkInFile(initial.client, initial.projectId, {
      rootId: initial.rootId,
      path: initial.path,
      hunk,
      sessionId: readCheckout.sessionId ?? sourceSessionId(),
      checkout: readCheckout.kind === "worktree" ? { worktreeId: readCheckout.worktreeId } : { checkoutTarget: "project" },
      before: initial.before,
      after: initial.doc,
      encoding: initial.encoding,
      baseSha256: initial.baseSha256 || undefined,
      tip: scopeEffectFor(initial.projectId, initial.rootId, initial.path)?.tip ?? null,
    });
    if (!res.ok) {
      setSaveError(res.conflict ? "Disk changed — review again." : res.error);
      return;
    }
    notifyUndo(res.label, res.undo, initial.projectId);
    void refreshScopeMarks();
  };

  return { runFileRevert, runSelectedVersionRestore, runListedRestore, runDeletedFileRestore, runFileUndo, runEditorHunkReject };
}
