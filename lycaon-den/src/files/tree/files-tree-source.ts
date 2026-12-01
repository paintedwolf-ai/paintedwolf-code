import type { Setter } from "solid-js";
import type { DirState } from "./files-tree-context.ts";
import type { FilesTreeScrollRestoration } from "./files-tree-scrolling.ts";
import { restoredFilesTreeDisclosures } from "./files-tree-intent-state.ts";
import type { SourceTreeCommand } from "../../api/types.ts";
import { retainFilesTreeSession, type FilesTreeSession } from "./files-tree-paged-session.ts";
import { FilesTreePathAbsentError, type TreePresentation } from "./files-tree-navigation.ts";
import { reportSurfaceFailure } from "../../notices/surface-failure.ts";
import { createDeferred, createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { scrollportMotionForHost } from "../../platform/scrolling/scrollport-motion.ts";
import { FILES_TREE_ROW_HEIGHT_PX } from "./project-files-tree-flat.ts";
import { getFilesTreeScrollTop } from "./files-tree-view-state.ts";
import { workspaceMismatchId } from "../source/source-workspace-identity.ts";
import { chatLocationsEpoch, recordChatLocations, refreshChatLocations } from "../source/chat-locations.ts";
import { type FilesTreeProps, type ActiveFile } from "./files-tree-context.ts";

function activeFileRevealKey(file: ActiveFile): string | null {
  return file ? `${file.rootId}\0${file.path}\0${file.revision ?? 0}` : null;
}


type SourceProps = Pick<FilesTreeProps, "projectId" | "workspaceId" | "roots" | "client" | "sessionId" | "worktreeIds" | "chatId" | "approvalsRevision" |
  "filterQuery" | "reviewScope" | "activeFile" | "navigationRevision" | "autoReveal" |
  "onWorkspaceMismatch" | "workspaceReady" | "onInitialLoadSettled" | "onSelectEntry">;

const TREE_FAILURE = {
  code: "files_tree_unavailable",
  title: "Files unavailable",
  suggestedAction: "Reopen the Files view to try again.",
};

export function createFilesTreeSource(props: SourceProps, deps: {
  navElement: () => HTMLElement | undefined;
  surfaceLive: () => boolean;
  restoration: FilesTreeScrollRestoration;
  virtualViewportHeight: () => number;
  virtualScrollTop: () => number;
  setVirtualScrollTop: Setter<number>;
  setDirStates: Setter<Record<string, DirState>>;
  presentedTree: () => { workspace: string; presentation: TreePresentation | undefined };
  navigationAim: () => unknown;
  hasNewReaderNavigation: () => boolean;
  cancelFocusNavigation: () => void;
  revealTreePath: (rootId: string, path: string, isDir: boolean, align: "nearest" | "start", signal: AbortSignal, follow?: boolean) => Promise<boolean | undefined>;
}) {
  let revealPathGeneration = 0;
  let seededWorkspaceKey = "";
  const [sourceView, setSourceView] = createSignal<FilesTreeSession>();
  const [viewVersion, setViewVersion] = createSignal(0);
  const state = createMemo(() => { viewVersion(); return sourceView()?.state(); });
  let automaticReveal: AbortController | undefined;
  let explicitReveal: AbortController | undefined;
  const currentFileAim = createMemo(() => activeFileRevealKey(props.activeFile));
  let suppressedAutomaticAim: { workspace: string; revision?: number; target: string | null } | undefined;
  onCleanup(() => explicitReveal?.abort());
  const cancelTreeReveal = () => {
    automaticReveal?.abort(); explicitReveal?.abort();
    suppressedAutomaticAim = untrack(() => ({
      workspace: props.workspaceId,
      revision: props.navigationRevision,
      target: currentFileAim(),
    }));
    const host = deps.navElement()?.closest<HTMLElement>(".den-files-tree-scroll-frame");
    if (host) scrollportMotionForHost(host)?.cancelReveal();
    deps.cancelFocusNavigation();
  };
  /** Tree failures reach the person through the notification stack. */
  const reportTreeError = (error: unknown) => {
    if ((error as { name?: string }).name === "AbortError") return;
    const replacement = workspaceMismatchId(error);
    if (replacement) props.onWorkspaceMismatch?.(replacement);
    else reportSurfaceFailure(TREE_FAILURE, error, props.projectId);
  };
  const runCommand = async (command: SourceTreeCommand) => {
    cancelTreeReveal();
    const view = sourceView();
    if (!view) return;
    await view.command(command, deps.presentedTree().presentation?.id);
  };
  /** A failed view or session names itself once per failure; the notice merges repeats. */
  const observeFailure = () => {
    let reported: unknown;
    createEffect(() => {
      viewVersion();
      const current = state();
      const failed = current?.state === "failed" ? current : undefined;
      const error = failed ? undefined : sourceView()?.error();
      return { failed, error, projectId: props.projectId };
    }, ({ failed, error, projectId }) => {
      const key = failed ?? error;
      if (!key) { reported = undefined; return; }
      if (key === reported) return;
      reported = key;
      if (failed) {
        untrack(() => reportSurfaceFailure(TREE_FAILURE, failed.failure?.message ?? "The file tree could not be prepared.", projectId));
      } else untrack(() => reportTreeError(error));
    });
  };

  function observeSession() {
    createEffect(() => {
      const current = state();
      const chat = props.chatId;
      return { project: props.projectId, locations: current?.intent.chat_id === chat ? current?.outside_locations ?? [] : [] };
    }, ({ project, locations }) => {
      untrack(() => recordChatLocations(project, locations));
    });
    createEffect(() => ({
      project: props.projectId,
      workspace: props.workspaceId,
      client: props.client,
      session: props.sessionId,
      worktrees: props.worktreeIds,
    }), ({ project, workspace, client, session, worktrees }) => {
      if (!project || !workspace || !client) { setSourceView(undefined); return; }
      const held = untrack(() => {
        const roots = new Set(props.roots.map(root => root.id));
        const disclosures = restoredFilesTreeDisclosures(workspace)?.filter(rule => roots.has(rule.address.root_id));
        return retainFilesTreeSession(client, project, workspace, session, {
          chat_id: props.chatId, disclosures, filter: props.filterQuery, review: props.reviewScope,
        }, worktrees);
      });
      if (seededWorkspaceKey !== workspace) {
        seededWorkspaceKey = workspace; deps.setDirStates({});
        deps.restoration.pendingScroll = getFilesTreeScrollTop(workspace);
        deps.setVirtualScrollTop(deps.restoration.pendingScroll ?? 0);
        deps.restoration.activeReveal = activeFileRevealKey(untrack(() => props.activeFile));
      }
      setSourceView(held.view);
      const unsubscribe = held.view.subscribe(() => setViewVersion(version => version + 1));
      return () => { unsubscribe(); held.release(); };
    });
    createEffect(() => ({
      view: sourceView(),
      live: deps.surfaceLive(),
      workspace: props.workspaceId,
    }), ({ view, live, workspace }) => {
      if (!view || !live) return;
      const detach = view.attach();
      const abort = new AbortController();
      // A failed first read still settles: the tree renders its failure.
      void view.ready(abort.signal).then(current => {
        abort.signal.throwIfAborted();
        const height = untrack(deps.virtualViewportHeight);
        const top = Math.min(deps.restoration.pendingScroll ?? untrack(deps.virtualScrollTop),
          Math.max(0, current.extent.rows * FILES_TREE_ROW_HEIGHT_PX - height));
        if (deps.restoration.pendingScroll != null) deps.setVirtualScrollTop(top);
        const start = Math.floor(top / FILES_TREE_ROW_HEIGHT_PX);
        return view.range(start, start + Math.ceil(height / FILES_TREE_ROW_HEIGHT_PX), abort.signal);
      }).catch(reportTreeError).finally(() => {
        if (!abort.signal.aborted && props.workspaceReady?.() !== false) props.onInitialLoadSettled?.(workspace);
      }).catch(() => undefined);
      return () => { abort.abort(); detach(); };
    });
    let approvalsRevision: number | undefined;
    createEffect(() => ({ revision: props.approvalsRevision, project: props.projectId }), ({ revision, project }) => {
      const changed = approvalsRevision !== undefined && revision !== approvalsRevision;
      approvalsRevision = revision;
      if (changed) untrack(() => refreshChatLocations(project));
    });
    createEffect(() => {
      const current = state();
      const project = props.projectId;
      const now = Date.now();
      const expires = Math.min(...(current?.outside_locations ?? []).flatMap(location => {
        const value = location.access?.expires_at ? Date.parse(location.access.expires_at) : NaN;
        return Number.isFinite(value) && value >= now ? [value] : [];
      }));
      return { project, expires, now };
    }, ({ project, expires, now }) => {
      if (!Number.isFinite(expires)) return;
      const timeout = setTimeout(() => refreshChatLocations(project), Math.min(2_147_483_647, Math.max(25, expires - now + 25)));
      return () => clearTimeout(timeout);
    });
    let previous: { view: FilesTreeSession; chat?: string; epoch: number } | undefined;
    createEffect(() => ({
      view: sourceView(),
      live: deps.surfaceLive(),
      chat: props.chatId,
      epoch: chatLocationsEpoch(props.projectId),
    }), ({ view, live, chat, epoch }) => {
      if (!view || !live) return;
      const earlier = previous;
      const reopening = earlier?.view !== view && !!view.state();
      previous = { view, chat, epoch };
      const abort = new AbortController();
      untrack(() => {
        void view.open().then(current => {
          if (abort.signal.aborted) return;
          const refresh = reopening || earlier?.view === view && earlier.epoch !== epoch;
          if (current.intent.chat_id === chat && (!refresh || !chat)) return;
          return view.command({ kind: "select_chat", chat_id: chat }, undefined, abort.signal);
        }).catch(error => {
          if (!abort.signal.aborted) reportTreeError(error);
        });
      });
      return () => abort.abort();
    });
    // Workspace refreshes can finish after the first frame arrives.
    createEffect(() => {
      viewVersion();
      const current = state();
      const presentation = sourceView()?.presentation();
      const hasFrame = presentation?.state?.id === current?.id && !!presentation?.frames.length;
      const empty = current?.state === "ready" && current.extent.rows === 0;
      const settled = !deps.surfaceLive() || current?.state === "preparing" || current?.state === "failed" || hasFrame || empty;
      return { workspace: props.workspaceId, settled: settled && props.workspaceReady?.() !== false };
    }, ({ workspace, settled }) => {
      if (settled) untrack(() => props.onInitialLoadSettled?.(workspace), false);
    });
    createEffect(() => ({ view: sourceView(), scope: props.reviewScope }), ({ view, scope }) => {
      if (!view) return;
      const abort = new AbortController();
      void view.open().then(current => {
        if (!abort.signal.aborted && JSON.stringify(current.intent.review) !== JSON.stringify(scope)) {
          cancelTreeReveal();
          return view.command({ kind: "review", scope }, undefined, abort.signal);
        }
      }).catch(reportTreeError);
      return () => abort.abort();
    });
  }

  function observeReveal() {
    onCleanup(() => { revealPathGeneration++; });
    createEffect(() => ({
      navigation: deps.navigationAim(),
      fresh: deps.hasNewReaderNavigation(),
    }), ({ fresh }) => {
      if (fresh) {
        explicitReveal?.abort();
        deps.restoration.pendingScroll = undefined;
        deps.restoration.activeReveal = null;
        revealPathGeneration++;
        const host = deps.navElement()?.closest<HTMLElement>(".den-files-tree-scroll-frame");
        if (host) scrollportMotionForHost(host)?.cancelReveal();
      }
    });
    const sourceViewIdentity = createMemo(() => state()?.id);
    let preparedTreePath: { view: FilesTreeSession; key: string } | undefined;
    createEffect(() => ({
      target: props.autoReveal === false ? null : props.activeFile,
      view: sourceView(),
      viewId: sourceViewIdentity(),
      live: deps.surfaceLive(),
      workspace: props.workspaceId,
      revision: props.navigationRevision,
    }), ({ target, view, viewId, live, workspace, revision }) => {
      if (!live) explicitReveal?.abort();
      if (!target || !view || !viewId || !live) return;
      const key = JSON.stringify([workspace, viewId, target.rootId, target.path, target.revision, revision]);
      // Editor presentation can deliver a target after newer tree input took control.
      if (suppressedAutomaticAim?.workspace === workspace &&
        (suppressedAutomaticAim.revision != null
          ? suppressedAutomaticAim.revision === revision
          : suppressedAutomaticAim.target === activeFileRevealKey(target))) return;
      if (target.revision != null && revision != null && target.revision !== revision) return;
      if (preparedTreePath?.view === view && preparedTreePath.key === key) return;
      explicitReveal?.abort();
      const abort = new AbortController();
      automaticReveal = abort;
      untrack(() => {
        const follow = deps.restoration.pendingScroll == null;
        void deps.revealTreePath(target.rootId, target.path, false, "nearest", abort.signal, follow).then(completed => {
          if (completed && !abort.signal.aborted) preparedTreePath = { view, key };
        }).catch(error => {
          if (abort.signal.aborted || error instanceof FilesTreePathAbsentError) return;
          reportTreeError(error);
        });
      });
      return () => abort.abort();
    });
  }

  function observeFilter() {
    const deferredFilterQuery = createDeferred(() => props.filterQuery ?? "");
    createEffect(() => ({ view: sourceView(), query: deferredFilterQuery() }), ({ view, query }) => {
      if (!view) return;
      const abort = new AbortController();
      void view.open().then(current => {
        if (!abort.signal.aborted && (current.intent.filter ?? "") !== query) {
          cancelTreeReveal();
          return view.command({ kind: "filter", query }, undefined, abort.signal);
        }
      }).catch(reportTreeError);
      return () => abort.abort();
    });
    return deferredFilterQuery;
  }
  const scrollToPath = (rootId: string, path: string, isDir: boolean) => {
    deps.restoration.pendingScroll = undefined;
    deps.restoration.activeReveal = null;
    const generation = ++revealPathGeneration;
    const host = deps.navElement()?.closest<HTMLElement>(".den-files-tree-scroll-frame");
    if (host) scrollportMotionForHost(host)?.cancelReveal();
    cancelTreeReveal();
    const abort = new AbortController(); explicitReveal = abort;
    void deps.revealTreePath(rootId, path, isDir, "start", abort.signal).then(completed => {
      if (!completed || abort.signal.aborted || generation !== revealPathGeneration) return;
      props.onSelectEntry({ rootId, path, kind: isDir ? "folder" : "file" });
      const selector = isDir ? ".den-files-tree__label--dir" : ".den-files-tree__label--file";
      const button = [...deps.navElement()?.querySelectorAll<HTMLButtonElement>(selector) ?? []]
        .find(button => button.dataset.root === rootId && button.dataset.path === path);
      button?.focus({ preventScroll: true });
    }).catch(error => {
      if (abort.signal.aborted || generation !== revealPathGeneration) return;
      reportTreeError(error);
    });
  };
  return { sourceView, viewVersion, state,
    cancelTreeReveal, reportTreeError, runCommand,
    observeFailure, observeSession, observeReveal, observeFilter, scrollToPath,
    advanceNavigation: () => ++revealPathGeneration,
    navigationGeneration: () => revealPathGeneration,
  };
}
