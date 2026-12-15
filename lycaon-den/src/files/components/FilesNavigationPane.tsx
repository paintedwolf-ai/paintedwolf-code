import { Show } from "solid-js";
import { SessionDatabasesPanel } from "../../components/databases/SessionDatabasesPanel.tsx";
import type { ComponentProps } from "@solidjs/web";
import { editorRevealInTreePref } from "../../settings/editor/editor-prefs.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { setSelectedFileVersion } from "../history/files-version-selection.ts";
import { ReviewLens } from "../review/ReviewLens.tsx";
import { FilesTree } from "../tree/FilesTree.tsx";
import { recordInventoryOpen } from "../tree/file-inventory.ts";
import type { ActiveFile, FilesTreeProps } from "../tree/files-tree-context.ts";
import { isAddedInScope, isInScope, resolvedScope, scopeBaseline } from "../tree/scope-resolution.ts";
import { leaveWalk } from "../walk/walk-store.ts";
import { FilesTreePane } from "./FilesTreePane.tsx";
import { chatLocation, ledgerAddress, treeAddress } from "../source/chat-locations.ts";
import { OUTSIDE_ROOT_LABEL, outsideRootId } from "../source/outside-namespace.ts";

type Props = Omit<ComponentProps<typeof FilesTreePane>, "tree" | "review"> &
  Pick<FilesTreeProps,
    "workspaceId" | "roots" | "sessionId" | "worktreeIds" | "retainPresentation" |
    "navigationRevision" | "navigationOrigin" | "onRevealMotionStart" |
    "selectedEntry" | "onSelectEntry" | "agentPresenceForPath" | "onOpenFile" |
    "onRevertFile" | "createEntry" | "renaming" | "onCommitRename" |
    "onCancelRename" | "onMovePath" | "onReady" | "onRowMenu" |
    "onWorkspaceMismatch" | "workspaceReady" | "onInitialLoadSettled"> & {
      navigationRevision: number;
      publishedTreeFile: ActiveFile;
      displayedTreeFile: ActiveFile;
      explicitTreeReveal: ActiveFile;
      scopeMarksVersion: number;
      onOpenReviewFile: ComponentProps<typeof ReviewLens>["onOpenFile"];
      /** The selected chat, whose locations outside the project the tree lists. */
      chatId?: string;
    };

export function FilesNavigationPane(props: Props) {
  const toLedger = (rootId: string, path: string) => ledgerAddress(props.projectId, outsideRootId(props.projectId), rootId, path);
  const toTree = <T extends { rootId: string; path: string; workspaceKey?: string }>(value: T | null | undefined): T | null => {
    if (!value) return null;
    if (value.workspaceKey) return value;
    const address = treeAddress(props.projectId, outsideRootId(props.projectId), value.rootId, value.path);
    if (!address) return null;
    return address.rootId === value.rootId && address.path === value.path ? value : { ...value, ...address };
  };
  const selectedTreeEntry = () => {
    const selected = props.selectedEntry;
    if (!editorRevealInTreePref() || selected?.kind !== "file") return selected;
    const explicit = props.explicitTreeReveal;
    if (explicit && explicit.revision === props.navigationRevision && explicit.rootId === selected.rootId &&
      explicit.path === selected.path) return selected;
    const displayed = props.displayedTreeFile;
    return displayed ? { ...displayed, kind: "file" as const } : selected;
  };
  const reviewScope = () => {
    void props.scopeMarksVersion;
    const baseline = scopeBaseline(props.projectId);
    return baseline ? { baseline, mark_user_edits: resolvedScope(props.projectId).markUserEdits } : undefined;
  };
  return (
    <FilesTreePane
      projectId={props.projectId}
      appStore={props.appStore}
      client={props.client}
      paneMode={props.paneMode}
      hidden={props.hidden}
      style={props.style}
      history={props.history}
      lifecycleHooks={props.lifecycleHooks}
      walkInitialFile={props.walkInitialFile}
      summarySelection={props.summarySelection}
      onOpenSummaryLocation={props.onOpenSummaryLocation}
      databases={
        <Show when={!props.hidden && props.client} keyed>{(client) =>
          <Show when={props.chatId} keyed>{(session) =>
            <SessionDatabasesPanel
              projectId={props.projectId}
              client={client}
              sessionId={session}
              review={props.paneMode === "review"}
              revision={JSON.stringify([
                props.appStore.state.sessionViewEpoch, props.appStore.state.approvalsRevision,
                props.appStore.state.projectTrustRevision, props.appStore.state.gitWorktreeEpoch,
                props.appStore.state.currentSession?.mode, props.scopeMarksVersion,
                props.roots.map((root) => [root.id, root.label]),
                Object.keys(props.appStore.state.sessionActivity?.[session]?.activities ?? {}),
              ])}
            />
          }</Show>
        }</Show>
      }
      review={
        <ReviewLens
          projectId={props.projectId}
          client={props.client}
          appStore={props.appStore}
          visible={props.paneMode === "review"}
          navigationRevision={props.navigationRevision}
          onOpenFile={props.onOpenReviewFile}
          onViewReviewed={(version) => {
            leaveWalk(props.projectId);
            const root = props.roots.find((entry) => entry.id === version.rootId);
            const key = openFilesBuffer(props.projectId, {
              rootId: version.rootId, rootLabel: root?.label ?? "repo",
              fileId: version.fileId, path: version.path, intent: "transient",
            });
            props.onSelectEntry({ rootId: version.rootId, path: version.path, kind: "file" });
            setSelectedFileVersion(props.projectId, key, version);
            recordInventoryOpen(props.projectId, { rootId: version.rootId, path: version.path });
          }}
          onRevertFile={props.onRevertFile}
          onRowMenu={(anchor, row) => props.onRowMenu?.({ x: anchor.clientX, y: anchor.clientY },
            { surface: "changed-file", rootId: row.rootId, path: row.path, name: row.basename })}
        />
      }
      tree={
        <Show when={props.roots.length > 0 || props.chatId} fallback={
          <p class="den-files-empty" data-testid="files-tree-no-roots">Attach a folder to browse its files.</p>
        }>
          <FilesTree
            projectId={props.projectId}
            workspaceId={props.workspaceId}
            visible={props.paneMode === "files"}
            roots={props.roots}
            onWorkspaceMismatch={props.onWorkspaceMismatch}
            workspaceReady={props.workspaceReady}
            onInitialLoadSettled={props.onInitialLoadSettled}
            client={props.client}
            sessionId={props.sessionId}
            worktreeIds={props.worktreeIds}
            chatId={props.chatId}
            approvalsRevision={props.appStore.state.approvalsRevision}
            reviewScope={reviewScope()}
            retainPresentation={props.retainPresentation}
            autoReveal={editorRevealInTreePref()}
            navigationRevision={props.navigationRevision}
            navigationOrigin={props.navigationOrigin}
            activeFile={editorRevealInTreePref() ? toTree(props.publishedTreeFile) : null}
            onRevealMotionStart={props.onRevealMotionStart}
            selectedEntry={toTree(selectedTreeEntry())}
            onSelectEntry={(entry) => props.onSelectEntry(entry.workspaceKey ? entry : { ...entry, ...toLedger(entry.rootId, entry.path) })}
            agentPresenceForPath={(rootId, path) => {
              const address = toLedger(rootId, path);
              return props.agentPresenceForPath?.(address.rootId, address.path) ?? null;
            }}
            inScope={(rootId, path) => {
              void props.scopeMarksVersion;
              const address = toLedger(rootId, path);
              return isInScope(props.projectId, address.rootId, address.path);
            }}
            addedInScope={(rootId, path) => {
              void props.scopeMarksVersion;
              const address = toLedger(rootId, path);
              return isAddedInScope(props.projectId, address.rootId, address.path);
            }}
            onOpenFile={(selection, intent) => {
              if (selection.workspaceKey) {
                props.onOpenFile(selection, intent);
                return;
              }
              const outside = chatLocation(props.projectId, selection.rootId);
              props.onOpenFile({ ...selection, ...toLedger(selection.rootId, selection.path), ...(outside ? { rootLabel: OUTSIDE_ROOT_LABEL, locationId: outside.id } : {}) }, intent);
            }}
            onRevertFile={props.onRevertFile ? (rootId, path) => {
              const address = toLedger(rootId, path);
              props.onRevertFile?.(address.rootId, address.path);
            } : undefined}
            createEntry={props.createEntry}
            renaming={props.renaming}
            onCommitRename={props.onCommitRename}
            onCancelRename={props.onCancelRename}
            onMovePath={props.onMovePath}
            onReady={props.onReady}
            onRowMenu={props.onRowMenu ? (anchor, target) => {
              if (target.surface !== "tree-row" || target.workspaceKey) return props.onRowMenu?.(anchor, target);
              const location = chatLocation(props.projectId, target.rootId);
              if (!location) return props.onRowMenu?.(anchor, target);
              props.onRowMenu?.(anchor, { ...target, ...toLedger(target.rootId, target.path), outsideLocation: location.id });
            } : undefined}
          />
        </Show>
      }
    />
  );
}
