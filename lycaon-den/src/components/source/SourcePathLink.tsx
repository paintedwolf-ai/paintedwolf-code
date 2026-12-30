import type { NavigationReference, NavigationTarget } from "../../api/types.ts";
import { Show, createMemo, createSignal, onCleanup } from "solid-js";
import {
  SOURCE_ENTRY_KIND_MISSING,
  SOURCE_ENTRY_KIND_UNKNOWN,
  openSourceLocation,
  sourceEntryKind,
  type OpenSourceLocationArgs,
  type SourceEntryKind,
} from "../../platform/navigation/open-source.ts";
import { isAbsolutePath } from "../../platform/files/reveal-in-file-manager.ts";
import { resolveLegacyLiveCandidates } from "../../files/source/file-open-target.ts";
import { NavigationChooser } from "../transcript/NavigationChooser.tsx";
import {
  displaySourcePath,
  exactRootAddress,
  resolveExactRootPath,
  resolveProjectFile,
  relativeUnderRoot,
  type ResolveProjectRoot,
} from "../../api/project-path.ts";
import { ContextMenu, type ContextMenuItem } from "../ContextMenu.tsx";
import {
  projectPathChatRef,
  projectPathMenuItems,
} from "../project-path-menu-items.ts";
import { cn } from "../../shared/cn.ts";
import { clickSelectedText } from "../../platform/interaction/selection-gesture.ts";
import { useSourceContext } from "./annotations/source-context.ts";
import { useChatDestinationScope } from "../../chat/composer/chat-destination-scope.tsx";
import type { ChatDestination } from "../../chat/composer/shared-composer-document.ts";
import { startChatAttachmentDrag } from "../../chat/composer/chat-attachment-drag.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { isOutsideRoot } from "../../files/source/outside-namespace.ts";
import { useNoticesOptional } from "../../notices/notice-reporter.tsx";
import { beginSourceNavigation } from "../../platform/navigation/source-navigation-intent.ts";
import type { ScopeChangeKind } from "../../files/components/files-scope-change-mark.ts";
import { NAVIGATION_ENTRY_KIND, NAVIGATION_STATUS } from "../../api/vocab.generated.ts";

export type SourcePathVariant = {
  size?: "sm";
  truncate?: boolean;
  strong?: boolean;
  chip?: boolean;
};

export type SourcePathLinkProps = SourcePathVariant & {
  /** Overrides the surrounding source context. */
  projectId?: string;
  /** Limits resolution to one attached root. */
  rootId?: string;
  /** Absolute, root-relative, or root-qualified path; absent paths render as labels. */
  path?: string;
  entryKind?: SourceEntryKind;
  line?: number;
  /** Inclusive end line when opening a selection range. */
  endLine?: number;
  handle?: string;
  /** Overrides the path, line, or handle label. */
  label?: string;
  rootRefs?: readonly ResolveProjectRoot[];
  /** Null omits Add to chat; absent uses the surrounding chat scope. */
  chatDestination?: ChatDestination | null;
  /** Host-verified openability; false renders plain text. */
  openable?: boolean;
  navigationTarget?: NavigationTarget;
  /** Multiple candidate targets when an activity or legacy path is ambiguous. */
  candidateTargets?: readonly NavigationTarget[];
  /** Verified repository containing the checkout. */
  repoId?: string;
  /** Verified checkout containing the file. */
  worktreeId?: string;
  /** Selects the target checkout in window inspection state on open. */
  selectCheckout?: boolean;
  /** Probes registered checkouts when a legacy activity lacks recorded locations. */
  legacyActivity?: boolean;
  /** Change colours apply only to plain labels (INV-SRC-12). */
  change?: ScopeChangeKind | null;
  /** Worker overlay; null selects the project tree. */
  jobId?: string | null;
};

const MISSING_PATH = "This path is missing from the attached project folders.";
const MISSING_OUTSIDE_PATH = "This outside path could not be found at its recorded location.";
const UNAVAILABLE_PATH = "This path is unavailable in the attached project folders.";
const WORKER_OUTSIDE_TREE_MESSAGE = "This location belongs to a worker workspace, outside the project tree.";

function missingPathNoticeMessage(target: OpenSourceLocationArgs): string {
  const isOutside =
    Boolean(target.fileId) ||
    Boolean(
      target.address?.kind === "exact" &&
        isOutsideRoot(target.projectId, target.address.rootId),
    );
  return isOutside ? MISSING_OUTSIDE_PATH : MISSING_PATH;
}

function publishPathNotice(
  notices: ReturnType<typeof useNoticesOptional>,
  code: string,
  title: string,
  message: string,
  suggestedAction?: string,
): void {
  notices.publish({
    severity: "warning",
    code,
    title,
    message,
    ...(suggestedAction ? { suggestedAction } : {}),
  });
}

function variantClass(props: SourcePathVariant): string {
  return cn(
    props.size === "sm" && "den-source-path--sm",
    props.truncate && "den-source-path--truncate",
    props.strong && "den-source-path--strong",
    props.chip && "den-source-path--chip",
  );
}

function defaultLabel(
  path?: string,
  line?: number,
  endLine?: number,
  handle?: string,
): string {
  const p = path ?? "";
  if (!p) return handle?.trim() || "";
  if (line == null || !Number.isFinite(line)) return p;
  if (
    endLine != null &&
    Number.isFinite(endLine) &&
    endLine !== line
  ) {
    return `${p}:${line}-${endLine}`;
  }
  return `${p}:${line}`;
}

export function SourcePathLink(props: SourcePathLinkProps) {
  let disposed = false;
  onCleanup(() => {
    disposed = true;
  });
  const source = useSourceContext();
  const notices = useNoticesOptional();
  const projectId = () => (props.projectId ?? source()?.projectId ?? "").trim();
  const rootRefs = () => props.rootRefs ?? source()?.rootRefs;
  const jobId = () =>
    props.jobId === undefined ? source()?.jobId : props.jobId ?? undefined;
  // The context names the workspace only for its own job.
  const workerWorkspace = () => {
    const id = jobId();
    return id && source()?.jobId === id ? source()?.workerWorkspace : undefined;
  };
  const scopedDestination = useChatDestinationScope();
  const chatDestination = () =>
    props.chatDestination === undefined ? scopedDestination() : props.chatDestination;

  const path = () => props.path ?? "";
  const label = () =>
    props.label ||
    defaultLabel(props.path, props.line, props.endLine, props.handle);
  const [menu, setMenu] = createSignal<{
    anchor: { x: number; y: number };
    items: ContextMenuItem[];
  } | null>(null);
  const [chooser, setChooser] = createSignal<{
    anchor: Element;
    reference: NavigationReference;
    busy: boolean;
    error?: string;
  } | null>(null);
  let buttonEl: HTMLButtonElement | undefined;
  let menuGeneration = 0;
  onCleanup(() => { menuGeneration++; });

  const sessionScope = () => {
    const sessionId = chatDestination()?.sessionId;
    return sessionId ? { sessionId } : {};
  };
  const recordedTarget = () => props.navigationTarget?.project_id === projectId() ? props.navigationTarget : undefined;
  const openArgsFromNavigationTarget = (target: NavigationTarget): OpenSourceLocationArgs => ({
    intent: "permanent",
    projectId: target.project_id,
    address: exactRootAddress(target.root_id, target.path),
    fileId: target.file_id,
    entryKind: target.entry_kind,
    jobId: target.worker_id,
    ...(target.workspace_key ? { workspaceKey: target.workspace_key, ...(target.incarnation ? { expectedIncarnation: target.incarnation } : {}) } : {}),
    ...sessionScope(),
    line: props.line,
    endLine: props.endLine,
    ...(target.repo_id ? { repoId: target.repo_id } : {}),
    ...(target.worktree_id ? { worktreeId: target.worktree_id, selectCheckout: props.selectCheckout ?? true } : {}),
  });
  const openTarget = (): OpenSourceLocationArgs => {
    const target = recordedTarget();
    if (target) return openArgsFromNavigationTarget(target);
    const worktreeId = props.worktreeId?.trim() || undefined;
    const repoId = props.repoId?.trim() || undefined;
    const resolvedRootId = resolvedPath()?.rootId ?? props.rootId;
    const resolvedRel = relativePath() ?? path();
    return {
      intent: "permanent",
      projectId: projectId(),
      address: resolvedRootId
        ? exactRootAddress(resolvedRootId, resolvedRel)
        : displaySourcePath(resolvedRel),
      entryKind: entryKind(),
      line: props.line,
      endLine: props.endLine,
      jobId: jobId(),
      ...workerWorkspace(),
      ...sessionScope(),
      ...(repoId ? { repoId } : {}),
      ...(worktreeId ? { worktreeId, selectCheckout: props.selectCheckout ?? true } : {}),
    };
  };

  const open = (anchorEl?: Element) => {
    const p = path();
    const pid = projectId();
    if (!p || !pid || props.openable === false) return;
    const targetAnchor = anchorEl ?? buttonEl;
    const candidates = (props.candidateTargets ?? []).filter((c) => c.project_id === pid);
    if (candidates.length > 1 && targetAnchor) {
      beginSourceNavigation();
      setChooser({
        anchor: targetAnchor,
        reference: {
          id: "candidates",
          syntax: "link",
          mention: p,
          status: "ambiguous",
          explicit: true,
          project_id: pid,
          path: p,
          candidates: [...candidates],
        },
        busy: false,
      });
      return;
    }
    if (props.legacyActivity && !recordedTarget() && !props.worktreeId && !props.rootId && !p.startsWith("@") && !isAbsolutePath(p)) {
      const client = getLycaonClient();
      const roots = rootRefs() ?? [];
      if (client && "browseProjectSource" in client && roots.length > 0 && (roots.length > 1 || "listGitWorktrees" in client)) {
        const navigation = beginSourceNavigation();
        void (async () => {
          try {
            const ref = await resolveLegacyLiveCandidates({
              client,
              projectId: pid,
              roots: roots.map((r) => ({ id: r.id, path: r.path })),
              path: p,
              sessionId: chatDestination()?.sessionId,
            });
            if (disposed || !navigation.current()) return;
            if (ref.status === NAVIGATION_STATUS.RESOLVED && ref.candidates?.[0]) {
              await openTargetLocation(openArgsFromNavigationTarget(ref.candidates[0]), navigation);
              return;
            }
            const resolvedAnchor = anchorEl ?? buttonEl;
            if (ref.status === NAVIGATION_STATUS.AMBIGUOUS && resolvedAnchor && resolvedAnchor.isConnected) {
              setChooser({ anchor: resolvedAnchor, reference: ref, busy: false });
              return;
            }
            publishPathNotice(notices, "source_path_unavailable", "Could not open that path", UNAVAILABLE_PATH);
          } catch (error) {
            if (disposed || !navigation.current()) return;
            notices.reportError(error);
          }
        })();
        return;
      }
    }
    if (!recordedTarget() && rootRefs()?.length && !resolvedPath()) {
      const kind = addressedKind();
      if (resolutionError() === "ambiguous" && targetAnchor && kind !== SOURCE_ENTRY_KIND_UNKNOWN) {
        beginSourceNavigation();
        const rootCandidates: NavigationTarget[] = (rootRefs() ?? []).map((root) => ({
          project_id: pid,
          root_id: root.id,
          path: p.replace(/^\/+/, ""),
          entry_kind: kind,
        }));
        setChooser({
          anchor: targetAnchor,
          reference: {
            id: "roots",
            syntax: "link",
            mention: p,
            status: "ambiguous",
            explicit: true,
            project_id: pid,
            path: p,
            candidates: rootCandidates,
          },
          busy: false,
        });
        return;
      }
      beginSourceNavigation();
      if (resolutionError() === "outside_roots") {
        if (isAbsolutePath(p)) {
          publishPathNotice(
            notices,
            "source_path_outside_roots",
            "Path is outside this project",
            `${p} is outside the attached project folders.`,
            "Attach its folder to this project, or open it from a registered location.",
          );
        } else {
          publishPathNotice(
            notices,
            "source_path_unattached_root",
            "Folder is not attached",
            `${p} refers to a folder that is not attached to this project.`,
            "Attach that folder to this project to open it here.",
          );
        }
      } else {
        publishPathNotice(notices, "source_path_unavailable", "Could not open that path", UNAVAILABLE_PATH);
      }
      return;
    }
    beginSourceNavigation();
    void openTargetLocation(openTarget());
  };

  const openTargetLocation = async (
    target: OpenSourceLocationArgs,
    intent?: ReturnType<typeof beginSourceNavigation>,
  ) => {
    try {
      const result = await (target.entryKind === SOURCE_ENTRY_KIND_UNKNOWN
        ? openSourceLocation(target, { client: getLycaonClient(), ...(intent ? { intent } : {}) })
        : intent
          ? openSourceLocation(target, { intent })
          : openSourceLocation(target));
      if (intent && (disposed || !intent.current())) return;
      if (result.status === "rejected") {
        if (result.kind === "worker_outside_tree") {
          publishPathNotice(
            notices,
            "worker_workspace_outside_tree",
            "Location is in a worker workspace",
            WORKER_OUTSIDE_TREE_MESSAGE,
            "Open the file from the Workers section in Files.",
          );
        } else if (result.error !== undefined) {
          notices.reportError(result.error);
        } else {
          publishPathNotice(notices, "source_path_unavailable", "Could not open that path", UNAVAILABLE_PATH);
        }
      }
      if (result.status === "noop") {
        if (result.reason === "missing") {
          publishPathNotice(
            notices,
            "source_path_missing",
            "Path could not be found",
            missingPathNoticeMessage(target),
          );
        } else {
          publishPathNotice(notices, "source_path_unavailable", "Could not open that path", UNAVAILABLE_PATH);
        }
      }
    } catch (error) { notices.reportError(error); }
  };

  const resolution = createMemo(() => {
    const p = path();
    const availableRoots = rootRefs() ?? [];
    if (recordedTarget() || !p || !availableRoots.length) return undefined;
    if (props.rootId) {
      const pinned = availableRoots.find((root) => root.id === props.rootId);
      return pinned
        ? resolveExactRootPath(pinned, exactRootAddress(pinned.id, p))
        : { error: "no_roots" as const };
    }
    return resolveProjectFile({ roots: availableRoots }, p);
  });
  const resolutionError = () => {
    const resolved = resolution();
    return resolved && "error" in resolved ? resolved.error : undefined;
  };
  const resolvedPath = () => {
    const resolved = resolution();
    return resolved && !("error" in resolved) ? resolved : undefined;
  };
  const absolutePath = () => resolvedPath()?.absolutePath;
  const relativePath = () => {
    const resolved = resolvedPath();
    const root = rootRefs()?.find((candidate) => candidate.id === resolved?.rootId);
    return root && resolved ? relativeUnderRoot(resolved.absolutePath, root.path) : undefined;
  };
  const entryKind = () => {
    if (relativePath() === ".") return "folder";
    return props.entryKind;
  };
  // An absent kind addresses a file, as it does for openSourceLocation.
  const addressedKind = (): SourceEntryKind => {
    const kind = entryKind();
    return kind === undefined ? NAVIGATION_ENTRY_KIND.FILE : kind;
  };
  const chatRef = createMemo(() => {
    const abs = absolutePath();
    const kind = addressedKind();
    if (!abs || kind === SOURCE_ENTRY_KIND_UNKNOWN) return null;
    return projectPathChatRef({
      absolutePath: abs,
      rootId: props.rootId,
      jobId: jobId() ?? (props.worktreeId?.trim() || undefined),
      projectId: projectId(),
      entryKind: kind,
      rootRefs: rootRefs() ?? [],
      chatDestination: chatDestination(),
    });
  });

  const openMenu = async (anchor: { x: number; y: number }) => {
    const resolved = resolvedPath();
    const relative = relativePath();
    if (!resolved || relative == null) return;
    const generation = ++menuGeneration;
    const target = openTarget();
    const refs = rootRefs() ?? [];
    const destination = chatDestination();
    try {
      const resolvedKind: SourceEntryKind =
        target.entryKind === undefined ? "file" : target.entryKind;
      const kind =
        resolvedKind === NAVIGATION_ENTRY_KIND.FILE || resolvedKind === NAVIGATION_ENTRY_KIND.FOLDER
          ? resolvedKind
          : await sourceEntryKind({
            projectId: target.projectId, rootId: resolved.rootId, path: relative,
            jobId: target.jobId, workspaceKey: target.workspaceKey, expectedIncarnation: target.expectedIncarnation, sessionId: target.sessionId,
            worktreeId: target.worktreeId,
          }, getLycaonClient());
      if (generation !== menuGeneration) return;
      if (kind === SOURCE_ENTRY_KIND_MISSING) {
        publishPathNotice(
          notices,
          "source_path_missing",
          "Path could not be found",
          missingPathNoticeMessage(target),
        );
        return;
      }
      setMenu({ anchor, items: projectPathMenuItems({
        line: target.line, absolutePath: resolved.absolutePath,
        rootId: target.address?.kind === "exact" ? target.address.rootId : resolved.rootId,
        jobId: target.jobId ?? target.worktreeId, projectId: target.projectId,
        entryKind: kind, rootRefs: refs, chatDestination: destination,
        onOpen: () => openTargetLocation({ ...target, entryKind: kind }),
      }) });
    } catch (error) { if (generation === menuGeneration) notices.reportError(error); }
  };

  return (
    <>
      <Show
        when={path() && projectId() && props.openable !== false}
        fallback={
          <Show when={label()}>
            {(text) => (
              <span
                class={cn("den-source-path-plain", variantClass(props))}
                data-file-change={props.change ?? undefined}
                data-tip={props.truncate ? text() : undefined}
                data-tip-when-clipped={props.truncate ? "" : undefined}
              >
                {text()}
              </span>
            )}
          </Show>
        }
      >
        <button
          ref={(el) => { buttonEl = el; }}
          type="button"
          class={cn("den-source-path-link", variantClass(props))}
          data-testid="source-path-link"
          data-file-change={props.change ?? undefined}
          data-project-id={projectId() || undefined}
          data-den-source-path={recordedTarget()?.path ?? relativePath() ?? (path() || undefined)}
          data-den-source-line={
            props.line != null && Number.isFinite(props.line)
              ? String(props.line)
              : undefined
          }
          data-den-source-end-line={
            props.endLine != null &&
            Number.isFinite(props.endLine) &&
            props.line != null &&
            props.endLine !== props.line
              ? String(props.endLine)
              : undefined
          }
          data-root-id={recordedTarget()?.root_id ?? resolvedPath()?.rootId ?? props.rootId}
          data-worktree-id={recordedTarget()?.worktree_id ?? props.worktreeId}
          draggable={chatRef() ? "true" : undefined}
          onDragStart={(event) => startChatAttachmentDrag(event, chatRef())}
          data-tip={props.truncate ? label() : undefined}
          data-tip-when-clipped={props.truncate ? "" : undefined}
          onClick={(e) => {
            e.stopPropagation();
            if (clickSelectedText(e, e.currentTarget)) return;
            open(e.currentTarget);
          }}
          onContextMenu={(e) => {
            const abs = absolutePath();
            if (!abs || !rootRefs()?.length) return;
            e.preventDefault();
            e.stopPropagation();
            void openMenu({ x: e.clientX, y: e.clientY });
          }}
        >
          {label()}
        </button>
      </Show>
      <Show when={menu()} keyed>
        {(state) => <ContextMenu anchor={state.anchor} items={state.items}
          onDismiss={() => { menuGeneration++; setMenu(null); }} />}
      </Show>
      <Show when={chooser()} keyed>
        {(state) => (
          <NavigationChooser
            anchor={state.anchor}
            reference={state.reference}
            busy={state.busy}
            error={state.error}
            roots={rootRefs()}
            onDismiss={() => setChooser(null)}
            onRetry={() => {
              setChooser(null);
              open(state.anchor);
            }}
            onOpen={(target) => {
              setChooser(null);
              void openTargetLocation(openArgsFromNavigationTarget(target));
            }}
          />
        )}
      </Show>
    </>
  );
}
