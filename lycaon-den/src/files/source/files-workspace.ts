import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type {
  ProjectRoot,
  SourceChange,
  SourceWatchCoverage,
  SourceWorkspace,
  SourceWorkspaceRoot
} from "../../api/types.ts";
import { reportProjectNoticeError } from "../../notices/notice-store.ts";
import { createPresentation } from "../../ui/presentation.ts";
import { useResidentLive } from "../../ui/resident-activity.ts";
import { restoreFilesHotExitForProject } from "../documents/files-hot-exit.ts";
import {
  WORKSPACE_IDENTITY_RECONCILE_LIMIT,
  workspaceFaultMessage,
  workspaceLookupRetryable,
  workspaceRetryMessage,
} from "./files-workspace-fault.ts";
import { isWorkerFileBuffer, isComposedBufferKind } from "../documents/project-files-buffer-kind.ts";
import { dropFilesBuffersForRoot } from "../documents/project-files-buffer-lifecycle.ts";
import { adoptFilesWorkspaceRoots } from "./adopt-files-workspace-roots.ts";
import { type FileBuffer } from "../documents/files-buffer-state.ts";
import { connectSourceTreeWorkspace, prepareSourceTreeWorkspace, type SourceTreeConnection } from "../tree/source-tree-store.ts";
import { sourceWatchNotice } from "./source-watch-notice.ts";
import { workspaceMismatchId } from "./source-workspace-identity.ts";
import { resolveSourceWorkspaceRoots } from "./source-workspace-roots.ts";
import { recordOutsideRoot } from "./outside-namespace.ts";
import { observeWorkspaceInvalidation } from "./workspace-invalidation.ts";
import { readSourceWorkspace } from "./read-source-workspace.ts";
import { dropRefusedPicks, isPickRefusal } from "../../components/git/git-worktree-inspection.ts";

type FilesWorkspacePresentation = {
  client: LycaonClient | null;
  scopeKey: string;
  workspaceId: string;
  roots: ProjectRoot[];
  /** The chat every read of this workspace carries; absent when the project's checkout answers. */
  address: string | undefined;
  worktreeIds?: readonly string[];
};

/** True when the displayed snapshot is this answer, so resolving it again publishes nothing. */
function samePresentation(shown: FilesWorkspacePresentation | undefined, next: FilesWorkspacePresentation): boolean {
  return shown != null &&
    shown.client === next.client &&
    shown.scopeKey === next.scopeKey &&
    shown.workspaceId === next.workspaceId &&
    shown.address === next.address &&
    (shown.worktreeIds?.join(",") ?? "") === (next.worktreeIds?.join(",") ?? "") &&
    JSON.stringify(shown.roots) === JSON.stringify(next.roots);
}

export function createFilesWorkspace(options: {
  projectId: string;
  roots: () => ProjectRoot[];
  client: () => LycaonClient | null;
  /** The chat whose workspace to resolve; it is never part of the scope key. */
  chatSessionId: () => string | undefined;
  worktreeIds?: () => readonly string[] | undefined;
  reachable: () => boolean;
  restoreHotExit: () => boolean;
}) {
  const client = options.client;
  const chatSessionId = options.chatSessionId;
  const worktrees = () => { const ids = options.worktreeIds?.(); return ids && ids.length > 0 ? ids : undefined; };
  let previousRootIds: Set<string> | undefined;
  createEffect(() => new Set(options.roots().map((root) => root.id)), (current) => {
    if (previousRootIds) {
      for (const rootId of previousRootIds) {
        if (!current.has(rootId)) {
          untrack(() => dropFilesBuffersForRoot(options.projectId, rootId), false);
        }
      }
    }
    previousRootIds = current;
  });
  let workspaceRequest = 0;
  let watchCoverageRequest = 0;
  let lastWorkspaceRefreshRevision = 0;
  let hotExitRestored = false;
  const workspacePresentation = createPresentation<FilesWorkspacePresentation>();
  onCleanup(workspacePresentation.dispose);
  const displayedWorkspace = workspacePresentation.displayed;
  const filesWorkspaceId = createMemo(() => displayedWorkspace()?.workspaceId ?? "");
  /** The chat that addresses this workspace: itself for its own worktree, none for a shared checkout. */
  const filesSourceAddress = createMemo(() => {
    const shown = displayedWorkspace();
    // Before the first answer, the selected chat addresses it.
    return shown ? shown.address : chatSessionId();
  });
  const filesWorktreeIds = createMemo(() => {
    const shown = displayedWorkspace();
    return shown ? shown.worktreeIds : worktrees();
  });
  const filesRoots = () =>
    displayedWorkspace()?.roots ?? (chatSessionId() ? [] : options.roots());
  const [workspaceError, setWorkspaceError] = createSignal<string | null>(null);
  const [workspaceFault, setWorkspaceFault] = createSignal<string | null>(null);
  const [workspaceSettled, setWorkspaceSettled] = createSignal(false);
  // Watch gaps explain why outside edits may be missing.
  const [watchCoverage, setWatchCoverage] = createSignal<
    Record<string, SourceWatchCoverage>
  >({});
  const recordWatchCoverage = (roots: readonly SourceWorkspaceRoot[]) => {
    setWatchCoverage(
      Object.fromEntries(roots.map((root) => [root.id.trim(), root.watch])),
    );
  };
  const refreshWatchCoverage = async () => {
    const c = client();
    if (!c || !options.reachable()) return;
    const sessionId = untrack(chatSessionId);
    const wt = untrack(worktrees);
    const request = workspaceRequest;
    const watchReq = ++watchCoverageRequest;
    const workspace = await readSourceWorkspace(c, options.projectId, sessionId, wt, { fresh: true });
    if (
      watchReq !== watchCoverageRequest ||
      request !== workspaceRequest ||
      c !== client() ||
      sessionId !== untrack(chatSessionId)
    ) return;
    recordWatchCoverage(workspace.roots);
  };
  const observationNoticeFor = (buffer: FileBuffer): string | null => {
    if (buffer.source || isWorkerFileBuffer(buffer) || isComposedBufferKind(buffer.kind)) return null;
    return sourceWatchNotice(watchCoverage()[buffer.rootId]);
  };
  const [workspaceRefreshRevision, setWorkspaceRefreshRevision] = createSignal(0);
  createEffect(() => ({ c: client(), projectId: options.projectId }), ({ c, projectId }) => {
    if (!c) return;
    return observeWorkspaceInvalidation(c, projectId, chatSessionId, () => {
      setWorkspaceRefreshRevision((revision) => revision + 1);
    });
  });
  const sourceRootsIdentity = createMemo(() =>
    options.roots()
      .map(
        (root) =>
          `${root.id}\u0000${root.path}\u0000${root.kind}\u0000${root.is_primary}\u0000${root.label}`,
      )
      .join("\u0001"),
  );
  const refreshProjectWorkspace = (workspaceId: string): boolean => {
    const nextWorkspace = workspaceId.trim();
    if (!nextWorkspace) return false;
    if (filesWorkspaceId() === nextWorkspace) return false;
    workspaceRequest += 1;
    setWorkspaceError(null);
    setTreeSettled(false);
    setWorkspaceSettled(false);
    setWorkspaceRefreshRevision((revision) => revision + 1);
    return true;
  };
  const [treeSettled, setTreeSettled] = createSignal(untrack(options.roots).length === 0);
  const live = useResidentLive();
  createEffect(() => live() ? {
    c: client(),
    projectId: options.projectId,
    reachable: options.reachable(),
    sessionId: chatSessionId(),
    wt: worktrees(),
    scopeKey: JSON.stringify([options.projectId, sourceRootsIdentity()]),
    revision: workspaceRefreshRevision(),
  } : undefined, (input) => {
    if (!input) return;
    const { c, projectId, reachable, sessionId, wt, scopeKey, revision } = input;
    const refreshedByChange = revision !== lastWorkspaceRefreshRevision;
    lastWorkspaceRefreshRevision = revision;
    const roots = untrack(options.roots, false);
    const request = ++workspaceRequest;
    watchCoverageRequest += 1;
    const candidate = untrack(workspacePresentation.begin);
    if (!reachable) {
      if (!sessionId) {
        candidate.publish({
          client: c,
          scopeKey,
          workspaceId: "",
          roots,
          address: undefined,
        });
      }
      setTreeSettled(true);
      setWorkspaceSettled(untrack(filesRoots, false).length > 0 || roots.length === 0);
      return;
    }
    if (!c) {
      setTreeSettled(true);
      setWorkspaceSettled(untrack(filesWorkspaceId, false).length > 0 || roots.length === 0);
      return;
    }
    const current = untrack(displayedWorkspace);
    const retainWorkspace = current?.client === c && current.scopeKey === scopeKey;
    if (!retainWorkspace) {
      setTreeSettled(false);
      setWorkspaceSettled(false);
    }
    setWorkspaceFault(null);
    let disposed = false;
    let retryTimer: ReturnType<typeof setTimeout> | undefined;
    // A listing naming another workspace re-resolves a bounded number of times.
    let identityReconciliations = 0;
    const resolveWorkspace = (attempt: number) => {
      if (disposed || request !== workspaceRequest) return;
      void readSourceWorkspace(c, projectId, sessionId, wt, { fresh: refreshedByChange || attempt > 0 })
        .then(async (workspace: SourceWorkspace) => {
          if (disposed || request !== workspaceRequest) return;
          const workspaceId = workspace.workspace_id.trim();
          if (!workspaceId) {
            throw new Error("Files workspace response is missing its identity.");
          }
          const address = workspace.session_scoped ? sessionId : undefined;
          recordOutsideRoot(projectId, workspace.outside_root_id);
          if (filesWorkspaceId() !== workspaceId) {
            setWorkspaceSettled(false);
            setTreeSettled(false);
          }
          const resolvedRoots = resolveSourceWorkspaceRoots(
            roots,
            workspace.roots,
          );
          recordWatchCoverage(workspace.roots);
          await prepareSourceTreeWorkspace({
            projectId,
            workspaceId,
            rootIds: resolvedRoots.map((root) => root.id),
            browse: (rootId, dir) =>
              wt ? c.browseProjectSource(projectId, { rootId, dir }, address, wt) : c.browseProjectSource(projectId, { rootId, dir }, address),
          });
          if (disposed || request !== workspaceRequest) return;
          adoptFilesWorkspaceRoots(projectId, workspace);
          const answer: FilesWorkspacePresentation = {
            client: c,
            scopeKey,
            workspaceId,
            roots: resolvedRoots,
            address,
            worktreeIds: wt,
          };
          const published = samePresentation(untrack(displayedWorkspace), answer)
            ? candidate.retain()
            : candidate.publish(answer);
          if (!published) return;
          // A tree settles itself once its first rows or a preparing view paint; no roots means no tree.
          setWorkspaceError(null);
          setWorkspaceFault(null);
          if (resolvedRoots.length === 0) setTreeSettled(true);
          if (options.restoreHotExit() !== false && !hotExitRestored) {
            hotExitRestored = true;
            restoreFilesHotExitForProject(projectId, resolvedRoots);
          }
          setWorkspaceSettled(true);
        })
        .catch((err: unknown) => {
          if (disposed || request !== workspaceRequest) return;
          setWorkspaceSettled(false);
          // Dropping a refused pick changes the carried ids, and that change is the one retry.
          if (isPickRefusal(err) && wt) return void dropRefusedPicks({ projectId, worktreeIds: wt });
          if (
            workspaceMismatchId(err) &&
            identityReconciliations < WORKSPACE_IDENTITY_RECONCILE_LIMIT
          ) {
            identityReconciliations += 1;
            resolveWorkspace(attempt + 1);
            return;
          }
          if (workspaceLookupRetryable(err)) {
            setWorkspaceError(workspaceRetryMessage(err));
            retryTimer = setTimeout(
              () => resolveWorkspace(attempt + 1),
              Math.min(15_000, 1000 * 2 ** Math.min(attempt, 4)),
            );
            return;
          }
          setWorkspaceError(null);
          setWorkspaceFault(workspaceFaultMessage(err));
          reportProjectNoticeError(err, projectId);
        });
    };
    resolveWorkspace(0);
    return () => {
      disposed = true;
      if (retryTimer !== undefined) clearTimeout(retryTimer);
    };
  });

  const [listingConnection, setListingConnection] = createSignal<SourceTreeConnection>();
  const [listingRevision, setListingRevision] = createSignal(0);
  createEffect(() => ({
    c: displayedWorkspace()?.client ?? null,
    workspaceId: filesWorkspaceId(),
    address: filesSourceAddress(),
    wt: filesWorktreeIds(),
    projectId: options.projectId,
  }), ({ c, workspaceId, address, wt, projectId }) => {
    if (!c || !workspaceId) {
      setListingConnection(undefined);
      return;
    }
    const connection = connectSourceTreeWorkspace({
      projectId,
      workspaceId,
      browse: (rootId, dir) => wt ? c.browseProjectSource(projectId, { rootId, dir }, address, wt) : c.browseProjectSource(projectId, { rootId, dir }, address),
    });
    // Read the same projection as the tree without adding watched directories.
    setListingConnection(connection);
    const unsubscribe = connection.subscribe(() => setListingRevision((revision) => revision + 1));
    return () => {
      unsubscribe();
      connection.disconnect();
    };
  });
  const observeDirectory = (rootId: string, dir: string) => {
    const connection = listingConnection();
    let active = true;
    connection?.observe([`${rootId}\0${dir}`], true);
    void connection?.load(rootId, dir).catch(error => {
      if (active) reportProjectNoticeError(error, options.projectId);
    });
    return () => { active = false; connection?.observe([], false); };
  };
  const directoryEntries = (rootId: string, dir: string) => {
    listingRevision();
    if (!workspaceSettled()) return undefined;
    const snapshot = listingConnection()?.get(rootId, dir);
    return snapshot && !snapshot.stale ? snapshot.listing.entries : undefined;
  };
  /** Host-confirmed lifecycle results reach listings before their watcher event. */
  const confirmDirectoryChange = (change: SourceChange) => listingConnection()?.confirm(change);

  return {
    directoryEntries, confirmDirectoryChange, observeDirectory, filesWorkspaceId, filesSourceAddress, filesWorktreeIds, filesRoots, workspaceError, workspaceFault, workspaceSettled,
    treeSettled, setTreeSettled, refreshProjectWorkspace, refreshWatchCoverage, observationNoticeFor
  };
}
