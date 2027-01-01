import { Match, Show, Switch, createEffect, createMemo, createSignal } from "solid-js";
import { chatLocation } from "../source/chat-locations.ts";
import { FilesScopeChangeMark } from "../components/FilesScopeChangeMark.tsx";
import { FilesRootWorktreeTag } from "./FilesRootWorktreeTag.tsx";
import { type FlatTreeRow } from "./project-files-tree-flat.ts";
import type { DisplayRow } from "./files-tree-display-model.ts";
import { type StickySlot } from "./files-tree-sticky.ts";
import { useTree } from "./files-tree-context.ts";
import { isImeComposition } from "../../platform/interaction/ime-composition.ts";
import {
  restoreSubstitutedCountCopy,
  restoreSubstitutedShortCountCopy,
  restoreUnavailableCountCopy,
  restoreUnavailableShortCountCopy,
  workerChangeAccessibleLabel,
  workerRestoreState,
  workerWorkspaceChangeSummaryCopy,
  workerWorkspaceLabel,
  workerWorkspaceShortStateCopy,
  workerWorkspaceStateCopy,
} from "../source/worker-workspaces.ts";
import {
  FileEntryRow,
  FileIcon,
  FolderIcon,
  NewFileIcon,
  NewFolderIcon,
  RenameRow,
  ShowLatest,
  StickyElisionRow,
  treeIndent,
  useRowEngagement,
} from "./FilesTreeRowItem.tsx";
import { APPROVAL_GRANT_SCOPE, TASK_SCOPE_MODE } from "../../api/vocab.generated.ts";

export function SwitchDisplayRow(props: { row: DisplayRow }) {
  const ctx = useTree();
  const rowOfKind = <Kind extends DisplayRow["kind"]>(kind: Kind) => {
    const row = props.row;
    return row.kind === kind ? row as Extract<DisplayRow, { kind: Kind }> : undefined;
  };
  const workspaceEntry = () => {
    const row = rowOfKind("entry")?.entry;
    return row?.isWorkspace ? row : undefined;
  };
  const entry = (isDirectory: boolean) => {
    const row = rowOfKind("entry")?.entry;
    return !row?.isWorkspace && row?.isDir === isDirectory ? row : undefined;
  };
  return (
    <Switch>
      <Match when={workspaceEntry()}>{(row) => <WorkspaceEntryRow row={row()} />}</Match>
      <Match when={entry(true)}>{(row) => <DirEntryRow row={row()} />}</Match>
      <Match when={entry(false)}>{(row) => (
        <FileEntryRow
          row={row()}
          renameFallback={(paddingLeft, entry) => (
            <>
              <RenameRow
                paddingLeft={paddingLeft}
                name={entry().name}
                path={entry().path}
                busy={ctx.renamingBusy()}
                onSubmit={(value) => ctx.submitRename(entry().rootId, entry().path, value, entry().isDir)}
                onCancel={() => ctx.cancelRename()}
              />
              <Show when={ctx.renameError()}>
                <p
                  class="den-files-tree__hint--error den-files-tree__hint"
                  role="alert"
                  data-testid="files-tree-rename-error"
                  style={{ "padding-left": paddingLeft }}
                >
                  {ctx.renameError()}
                </p>
              </Show>
            </>
          )}
        />
      )}</Match>
      <Match when={rowOfKind("naming")}>{(row) => <NamingRow display={row()} />}</Match>
      <Match when={rowOfKind("create-error")}>{(row) => (
        <p
          class="den-files-tree__hint--error den-files-tree__hint"
          role="alert"
          data-testid="files-tree-new-entry-error"
          style={{ "padding-left": treeIndent(row().depth, ctx.fold(), 16) }}
        >
          {row().message}
        </p>
      )}</Match>
      <Match when={rowOfKind("empty")}>{(row) => (
        <p class="den-files-tree__hint" style={{ "padding-left": treeIndent(row().depth, ctx.fold()) }}>
          Empty folder.
        </p>
      )}</Match>
      <Match when={rowOfKind("error")}>{(row) => (
        <p class="den-files-tree__hint--error den-files-tree__hint truncate" role="alert" data-tip={row().message}>
          {row().message}
        </p>
      )}</Match>
      <Match when={props.row.kind === "outside-section"}>
        <h3 class="den-files-tree__section" data-testid="files-tree-outside-section">
          <span class="truncate">Outside project</span>
        </h3>
      </Match>
      <Match when={props.row.kind === "workers-section"}>
        <h3 class="den-files-tree__section" data-testid="files-tree-workers-section">
          <span class="truncate">Workers</span>
        </h3>
      </Match>
      <Match when={props.row.kind === "workers-unavailable"}>
        <div
          class="den-files-tree__workers-unavailable"
          data-testid="files-tree-workers-unavailable-row"
        >
          <span
            class="den-files-tree__worker-meta--full"
            data-testid="files-tree-workers-unavailable"
            data-tip="Workers couldn't be loaded"
          >
            Workers couldn't be loaded
          </span>
        </div>
      </Match>
      <Match when={props.row.kind === "workers-unavailable-action"}>
        <div
          class="den-files-tree__workers-unavailable"
          data-testid="files-tree-workers-unavailable-action-row"
        >
          <button
            type="button"
            class="den-files-tree__worker-action den-files-tree__worker-action--flush"
            data-testid="files-tree-workers-retry"
            onClick={() => ctx.retryWorkers()}
          >
            Try again
          </button>
        </div>
      </Match>
    </Switch>
  );
}

/** All pinned rows use the same viewport coordinates and paint order. */
export function StickySlotBox(props: {
  slotKey: string;
  slots: () => readonly StickySlot[];
  tops: () => readonly number[];
}) {
  const index = () => props.slots().findIndex(slot => slot.key === props.slotKey);
  return (
    <ShowLatest when={props.slots()[index()]}>
      {slot => (
        <div
          class="den-files-tree-sticky__slot"
          style={{
            transform: `translateY(${props.tops()[index()] ?? 0}px)`,
            // Outer rows paint above inner rows.
            "z-index": String(props.slots().length - index()),
          }}
        >
          <StickySlotRow slot={slot()} />
        </div>
      )}
    </ShowLatest>
  );
}

function StickySlotRow(props: { slot: StickySlot }) {
  return (
    <Switch>
      <Match when={props.slot.kind === "folder" && props.slot.ancestor.entry.isWorkspace ? props.slot.ancestor : undefined}>
        {ancestor => <WorkspaceEntryRow row={ancestor().entry} surface="sticky" displayIndex={ancestor().displayIndex} />}
      </Match>
      <Match when={props.slot.kind === "folder" && !props.slot.ancestor.entry.isWorkspace ? props.slot.ancestor : undefined}>
        {ancestor => <DirEntryRow row={ancestor().entry} surface="sticky" displayIndex={ancestor().displayIndex} />}
      </Match>
      <Match when={props.slot.kind === "elision" ? props.slot.hidden : undefined}>
        {hidden => <StickyElisionRow hidden={hidden()} />}
      </Match>
    </Switch>
  );
}

function WorkspaceEntryRow(props: {
  row: FlatTreeRow;
  surface?: "tree" | "sticky";
  displayIndex?: number;
}) {
  const ctx = useTree();
  const row = () => props.row;
  const sticky = () => props.surface === "sticky";
  const wsKey = () => row().workspaceKey ?? row().rootId;
  const descriptor = () => ctx.workerWorkspace(wsKey());
  const state = () => descriptor()?.state ?? row().workspaceState ?? "ready";
  const restore = () => workerRestoreState(ctx.props.projectId, wsKey());
  const label = () => workerWorkspaceLabel(descriptor(), row().name);
  const expandable = () => state() === "ready" || row().holdsScratch === true;
  const expanded = () => expandable() && row().expanded === true;
  const isSelected = createMemo(
    () =>
      ctx.props.selectedEntry?.kind === "folder" &&
      ctx.props.selectedEntry.rootId === row().rootId &&
      ctx.props.selectedEntry.path === row().path &&
      (ctx.props.selectedEntry.workspaceKey ?? "") === wsKey(),
  );
  const changeSummary = () => row().changeSummary ?? descriptor()?.change_summary;
  const changesUnavailable = () => Boolean(row().changesUnavailable ?? descriptor()?.changes_unavailable);
  const statusSummary = () => {
    const restoreState = restore();
    if (restoreState.restoring) return "Restoring…";
    if (restoreState.error) return restoreState.error;
    if (state() !== "ready") return workerWorkspaceStateCopy(state());
    return workerWorkspaceChangeSummaryCopy(changeSummary(), changesUnavailable());
  };
  const accessibleName = () => {
    const summary = statusSummary();
    return summary ? `${label()}, ${summary}` : label();
  };
  const bindingJobId = () => descriptor()?.binding_job_id ?? "";
  const unavailableCount = () => restore().report?.unavailableFiles.length ?? 0;
  const substitutedCount = () => restore().report?.substitutedFiles.length ?? 0;
  const hasRestoreReport = () => unavailableCount() > 0 || substitutedCount() > 0;
  const readyIdle = () => !restore().restoring && !restore().error && state() === "ready";
  const hasActionButton = () =>
    !sticky() && ((state() === "cleared" && !restore().restoring) || state() === "volume_unavailable");

  return (
    <div
      class={["den-files-tree__row den-files-tree__row--workspace", {
        "den-files-tree__row--active": isSelected(),
        "den-files-tree__row--sticky": sticky(),
      }]}
      style={{ "padding-left": treeIndent(row().depth, ctx.fold()) }}
      data-files-ctx="no-menu"
      data-testid={sticky() ? "files-tree-sticky-workspace" : "files-tree-workspace"}
      data-root={row().rootId}
      data-path={row().path}
      data-workspace-key={wsKey()}
      data-workspace-state={state()}
      data-name={label()}
      data-isdir={expandable() ? "true" : "false"}
    >
      <Show when={expandable()} fallback={<span class="den-files-tree__twisty-spacer" aria-hidden="true" />}>
        <button
          type="button"
          class={["den-files-tree__twisty", { "den-files-tree__twisty--open": expanded() }]}
          aria-label={expanded() ? `Collapse ${label()}` : `Expand ${label()}`}
          aria-expanded={expanded() ? "true" : "false"}
          tabindex={-1}
          data-testid="files-tree-workspace-toggle"
          data-workspace-key={wsKey()}
          onClick={(e) => void ctx.toggleDir(row().rootId, row().path, { recursiveCollapse: e.altKey, workspaceKey: wsKey() })}
        >
          <span class="den-files-tree__twisty-mark" aria-hidden="true" />
        </button>
      </Show>
      <button
        type="button"
        class={["den-files-tree__label den-files-tree__label--workspace", {
          "den-files-tree__label--dir": expandable(),
        }]}
        aria-label={accessibleName()}
        aria-expanded={expandable() ? (expanded() ? "true" : "false") : undefined}
        aria-current={isSelected() ? "true" : undefined}
        tabindex={sticky() || !ctx.isTreeTabStop(row()) ? -1 : 0}
        data-testid="files-tree-workspace-label"
        data-root={row().rootId}
        data-path={row().path}
        data-workspace-key={wsKey()}
        data-workspace-state={state()}
        onFocus={() => {
          if (!sticky()) ctx.rememberTreeFocus(row());
        }}
        onClick={() => {
          if (sticky()) {
            const idx = props.displayIndex;
            if (idx != null) ctx.activateStickyFolder(idx, row().rootId, row().path, wsKey());
            return;
          }
          if (expandable()) {
            void ctx.selectFolder(row().rootId, row().path, false, wsKey());
          } else if (state() === "cleared" && !restore().restoring) {
            void ctx.restoreWorkspace(wsKey());
          }
        }}
      >
        <span
          class="den-files-tree__name--workspace"
          data-tip={hasActionButton() ? `${label()} · ${workerWorkspaceStateCopy(state())}` : label()}
        >
          {label()}
        </span>
        <Show when={restore().restoring}>
          <span class="den-files-tree__worker-meta" data-testid="files-tree-workspace-restoring" data-tip="Restoring…">
            Restoring…
          </span>
        </Show>
        <Show when={!restore().restoring && workerWorkspaceShortStateCopy(state()) && !restore().error && !hasActionButton()}>
          <span
            class="den-files-tree__worker-meta"
            data-testid="files-tree-workspace-state"
            data-tip={workerWorkspaceStateCopy(state())}
          >
            {workerWorkspaceShortStateCopy(state())}
          </span>
        </Show>
        <Show when={readyIdle() && !hasRestoreReport() && changesUnavailable()}>
          <span
            class="den-files-tree__worker-meta"
            data-testid="files-tree-workspace-changes-unavailable"
            data-tip="Changes not shown"
          >
            Changes not shown
          </span>
        </Show>
        <Show when={readyIdle() && !hasRestoreReport() && !changesUnavailable() && (changeSummary()?.changed ?? 0) > 0}>
          <span
            class="den-files-tree__worker-meta"
            data-testid="files-tree-workspace-changed-count"
            data-tip={workerWorkspaceChangeSummaryCopy(changeSummary(), false)}
          >
            {changeSummary()?.changed ?? 0} changed
          </span>
        </Show>
      </button>
      <Show when={!sticky() && bindingJobId() && readyIdle() && !hasRestoreReport() && !changesUnavailable() && (changeSummary()?.changed ?? 0) === 0 && (changeSummary()?.deleted ?? 0) > 0}>
        <button
          type="button"
          class="den-files-tree__worker-link"
          tabindex={-1}
          data-testid="files-tree-workspace-deleted-count"
          data-tip={`${changeSummary()?.deleted ?? 0} deleted`}
          onClick={(e) => {
            e.stopPropagation();
            ctx.openWorkerDetail(bindingJobId(), "changed-paths");
          }}
        >
          {changeSummary()?.deleted ?? 0} deleted
        </button>
      </Show>
      <Show when={!sticky() && bindingJobId() && readyIdle() && unavailableCount() > 0}>
        <button
          type="button"
          class="den-files-tree__worker-link"
          tabindex={-1}
          data-testid="files-tree-workspace-restore-unavailable"
          aria-label={restoreUnavailableCountCopy(unavailableCount())}
          data-tip={restoreUnavailableCountCopy(unavailableCount())}
          onClick={(e) => {
            e.stopPropagation();
            ctx.openWorkerDetail(bindingJobId(), "restore-report");
          }}
        >
          {restoreUnavailableShortCountCopy(unavailableCount())}
        </button>
      </Show>
      <Show when={!sticky() && bindingJobId() && readyIdle() && unavailableCount() === 0 && substitutedCount() > 0}>
        <button
          type="button"
          class="den-files-tree__worker-link"
          tabindex={-1}
          data-testid="files-tree-workspace-restore-substituted"
          aria-label={restoreSubstitutedCountCopy(substitutedCount())}
          data-tip={restoreSubstitutedCountCopy(substitutedCount())}
          onClick={(e) => {
            e.stopPropagation();
            ctx.openWorkerDetail(bindingJobId(), "restore-report");
          }}
        >
          {restoreSubstitutedShortCountCopy(substitutedCount())}
        </button>
      </Show>
      <Show when={!sticky() && restore().error}>
        <span class="den-files-tree__worker-error" role="alert" data-testid="files-tree-workspace-restore-error">
          {restore().error}
        </span>
      </Show>
      <Show when={!sticky() && state() === "cleared" && !restore().restoring}>
        <button
          type="button"
          class="den-files-tree__worker-action"
          tabindex={-1}
          data-testid="files-tree-workspace-restore"
          data-tip={workerWorkspaceStateCopy(state())}
          onClick={(e) => {
            e.stopPropagation();
            void ctx.restoreWorkspace(wsKey());
          }}
        >
          {restore().error ? "Try again" : "Restore"}
        </button>
      </Show>
      <Show when={!sticky() && state() === "volume_unavailable"}>
        <button
          type="button"
          class="den-files-tree__worker-action"
          tabindex={-1}
          data-testid="files-tree-workspace-retry"
          data-tip={workerWorkspaceStateCopy(state())}
          onClick={(e) => {
            e.stopPropagation();
            void ctx.retryWorkspace(wsKey());
          }}
        >
          Try again
        </button>
      </Show>
    </div>
  );
}

function DirEntryRow(props: {
  row: FlatTreeRow;
  surface?: "tree" | "sticky";
  displayIndex?: number;
}) {
  const ctx = useTree();
  const row = () => props.row;
  const sticky = () => props.surface === "sticky";
  const isRoot = () => row().isRoot;
  const isWorker = () => Boolean(row().workspaceKey);
  const location = () => isWorker() ? undefined : chatLocation(ctx.props.projectId, row().rootId);
  const unavailable = () => isRoot() && location()?.available === false;
  const access = () => location()?.access;
  const accessDetails = () => {
    const grant = access();
    if (!grant) return "No saved agent access";
    const scope = grant.scope === APPROVAL_GRANT_SCOPE.CHAT ? "This chat" : grant.scope === APPROVAL_GRANT_SCOPE.PROJECT ? "Project" : "Device";
    const expiry = grant.expires_at ? ` · Expires ${new Date(grant.expires_at).toLocaleString()}` : "";
    return `${scope} · ${grant.tree ? "Folder" : "Exact file"} · ${grant.path}${expiry}`;
  };
  const isRenamingSelf = createMemo(
    () => !sticky() && !isWorker() && ctx.props.renaming?.rootId === row().rootId && ctx.props.renaming?.path === row().path,
  );
  const isDropTarget = createMemo(
    () => !sticky() && !isWorker() && ctx.dropTarget()?.rootId === row().rootId && ctx.dropTarget()?.dir === row().path,
  );
  const isInvalidDropTarget = createMemo(() => isDropTarget() && ctx.dropAssessment()?.valid === false);
  const isPendingTarget = createMemo(
    () => !sticky() && !isWorker() && ctx.movePending()?.target.rootId === row().rootId && ctx.movePending()?.target.dir === row().path,
  );
  const isDragSource = createMemo(
    () => !sticky() && !isWorker() && ctx.dragSource()?.rootId === row().rootId && ctx.dragSource()?.path === row().path,
  );
  const isSelected = createMemo(
    () =>
      ctx.props.selectedEntry?.kind === "folder" &&
      ctx.props.selectedEntry.rootId === row().rootId &&
      ctx.props.selectedEntry.path === row().path &&
      (ctx.props.selectedEntry.workspaceKey ?? "") === (row().workspaceKey ?? ""),
  );
  const expanded = () => row().expanded === true;
  const rowPaddingLeft = () => treeIndent(row().depth, ctx.fold());
  const engagement = useRowEngagement();

  return (
    <Show
      when={!isRenamingSelf()}
      fallback={
        <>
          <RenameRow
            paddingLeft={rowPaddingLeft()}
            name={row().name}
            path={row().path}
            busy={ctx.renamingBusy()}
            onSubmit={(value) => ctx.submitRename(row().rootId, row().path, value, row().isDir)}
            onCancel={() => ctx.cancelRename()}
          />
          <Show when={ctx.renameError()}>
            <p
              class="den-files-tree__hint--error den-files-tree__hint"
              role="alert"
              data-testid="files-tree-rename-error"
              style={{ "padding-left": rowPaddingLeft() }}
            >
              {ctx.renameError()}
            </p>
          </Show>
        </>
      }
    >
      <div
        class={["den-files-tree__row", {
          "den-files-tree__row--root": isRoot(),
          "den-files-tree__row--active": isSelected(),
          "den-files-tree__row--drop-target": isDropTarget(),
          "den-files-tree__row--drop-invalid": isInvalidDropTarget(),
          "den-files-tree__row--move-pending": isPendingTarget(),
          "den-files-tree__row--dragging": isDragSource(),
          "den-files-tree__row--sticky": sticky(),
        }]}
        style={{ "padding-left": rowPaddingLeft() }}
        data-files-ctx="tree-row"
        data-testid={sticky() ? "files-tree-sticky-dir" : "files-tree-dir"}
        data-root={row().rootId}
        data-path={row().path}
        data-workspace-key={row().workspaceKey}
        data-name={row().name}
        data-isdir="true"
        data-isroot={isRoot() ? "true" : "false"}
        onMouseOver={engagement.enter}
        onMouseOut={engagement.leave}
        onFocusIn={engagement.focus}
        onFocusOut={engagement.blur}
        onPointerDown={(event) => {
          if (!sticky() && !location() && !isWorker()) ctx.onRowPointerDown(row().rootId, row().path, row().name, true, event);
        }}
        onContextMenu={(e) => {
          e.preventDefault();
          e.stopPropagation();
          ctx.openRowMenu(e, {
            surface: "tree-row",
            rootId: row().rootId,
            path: row().path,
            name: row().name,
            isDir: true,
            isRoot: isRoot(),
            ...(row().workspaceKey ? { workspaceKey: row().workspaceKey } : {}),
          });
        }}
      >
        <button
          type="button"
          class={["den-files-tree__twisty", { "den-files-tree__twisty--open": expanded() }]}
          aria-label={expanded() ? `Collapse ${row().name}` : `Expand ${row().name}`}
          aria-expanded={expanded() ? "true" : "false"}
          tabindex={-1}
          disabled={unavailable()}
          data-testid="files-tree-dir-toggle"
          data-root={row().rootId}
          data-dir={row().path}
          data-workspace-key={row().workspaceKey}
          onClick={(e) => void ctx.toggleDir(row().rootId, row().path, { recursiveCollapse: e.altKey, workspaceKey: row().workspaceKey })}
        >
          <span class="den-files-tree__twisty-mark" aria-hidden="true" />
        </button>
        <button
          type="button"
          class="den-files-tree__label den-files-tree__label--dir"
          aria-label={row().containsChanges ? `${row().name}, ${workerChangeAccessibleLabel(undefined, undefined, true)}` : undefined}
          aria-expanded={expanded() ? "true" : "false"}
          aria-current={isSelected() ? "true" : undefined}
          aria-disabled={unavailable() ? "true" : undefined}
          aria-keyshortcuts="Shift+F10"
          tabindex={sticky() || !ctx.isTreeTabStop(row()) ? -1 : 0}
          data-root={row().rootId}
          data-path={row().path}
          data-workspace-key={row().workspaceKey}
          onFocus={() => {
            if (!sticky()) ctx.rememberTreeFocus(row());
          }}
          onClick={() => {
            if (unavailable()) return;
            if (sticky()) {
              const idx = props.displayIndex;
              if (idx != null) ctx.activateStickyFolder(idx, row().rootId, row().path, row().workspaceKey);
              return;
            }
            void ctx.selectFolder(row().rootId, row().path, false, row().workspaceKey);
          }}
        >
          <Show when={!isRoot()}>
            <FolderIcon open={expanded()} />
          </Show>
          <span class="den-files-tree__name" data-file-change={row().deleted ? "deleted" : undefined}
            data-tip={isRoot() ? location()?.path : undefined}>
            {isRoot() && !location() && !isWorker() ? `@${row().name}` : row().name}
          </span>
          <Show when={row().containsChanges}>
            <span
              class="den-files-tree__worker-dot"
              data-testid="files-tree-worker-contains-changes"
              aria-hidden="true"
            />
          </Show>
          <Show when={isRoot() && location()}>
            <span class="den-files-tree__outside-tag" data-tip={accessDetails()}>
              {location()?.available === false ? "Unavailable" : access()?.mode === TASK_SCOPE_MODE.WRITE ? "Agent write" : access()?.mode === TASK_SCOPE_MODE.READ ? "Agent read" : "No saved access"}
            </span>
          </Show>
          <Show when={isRoot() && !location() && !isWorker()}>
            <FilesRootWorktreeTag projectId={ctx.props.projectId} rootId={row().rootId} />
          </Show>
          <Show when={row().deleted}>
            <FilesScopeChangeMark change={{ kind: "deleted", subject: "view" }} surface="tree" />
          </Show>
        </button>
        <Show when={isDropTarget() || isPendingTarget()}>
          <span class="den-files-tree__drop-label" aria-hidden="true">
            {isPendingTarget() ? "Moving…" : isInvalidDropTarget() ? "Not available" : "Move here"}
          </span>
        </Show>
        <Show when={!sticky() && engagement.engaged() && !location() && !isWorker()}>
          <button
            type="button"
            class="den-files-tree__add"
            tabindex={-1}
            data-tip-pos="below"
            aria-label={`New file in ${row().name}`}
            data-testid="files-tree-new-file"
            data-root={row().rootId}
            data-dir={row().path}
            onClick={() => void ctx.startNaming(row().rootId, row().path, "file")}
          >
            <NewFileIcon />
          </button>
          <button
            type="button"
            class="den-files-tree__add"
            tabindex={-1}
            data-tip-pos="below"
            aria-label={`New folder in ${row().name}`}
            data-testid="files-tree-new-folder"
            data-root={row().rootId}
            data-dir={row().path}
            onClick={() => void ctx.startNaming(row().rootId, row().path, "folder")}
          >
            <NewFolderIcon />
          </button>
          <button
            type="button"
            class="den-files-tree__more"
            tabindex={-1}
            aria-label={`More actions for ${row().name}`}
            aria-haspopup="menu"
            onClick={(e) =>
              ctx.openRowMenu(e, {
                surface: "tree-row",
                rootId: row().rootId,
                path: row().path,
                name: row().name,
                isDir: true,
                isRoot: isRoot(),
              })
            }
            onContextMenu={(e) =>
              ctx.openRowMenu(e, {
                surface: "tree-row",
                rootId: row().rootId,
                path: row().path,
                name: row().name,
                isDir: true,
                isRoot: isRoot(),
              })
            }
          >
            ⋯
          </button>
        </Show>
      </div>
    </Show>
  );
}

function NamingRow(props: { display: Extract<DisplayRow, { kind: "naming" }> }) {
  const ctx = useTree();
  const d = () => props.display;
  const [nameEl, setNameEl] = createSignal<HTMLInputElement>();
  const st = () => ctx.dirState(d().rootId, d().dir);
  createEffect(nameEl, (element) => element?.focus());
  return (
    <div
      class="den-files-tree__row gap-2 pr-2"
      style={{ "padding-left": treeIndent(d().depth + 1, ctx.fold(), 16) }}
      data-files-ctx="no-menu"
    >
      <Show when={d().entryKind === "folder"} fallback={<FileIcon />}>
        <FolderIcon />
      </Show>
      <input
        ref={setNameEl}
        type="text"
        class="den-files-tree__name-input"
        data-testid="files-tree-new-entry-input"
        data-files-ctx="no-menu"
        aria-label={
          d().entryKind === "folder"
            ? `New folder name in ${d().dir === "." ? d().rootLabel : d().dir}`
            : `New file name in ${d().dir === "." ? d().rootLabel : d().dir}`
        }
        placeholder={d().entryKind === "folder" ? "folder-name" : "name.ts"}
        spellcheck={false}
        autocomplete="off"
        disabled={st().creating}
        value={st().namingDraft}
        onInput={(e) => ctx.setNamingDraft(d().rootId, d().dir, e.currentTarget.value)}
        onKeyDown={(e) => {
          if (isImeComposition(e)) return;
          if (e.key === "Enter") {
            e.preventDefault();
            void ctx.submitName(d().rootId, d().rootLabel, d().dir, e.currentTarget.value);
          } else if (e.key === "Escape") {
            e.preventDefault();
            e.stopPropagation();
            ctx.cancelNaming(d().rootId, d().dir);
          }
        }}
        onBlur={(e) => {
          if (!e.currentTarget.value.trim() && !st().creating) {
            ctx.cancelNaming(d().rootId, d().dir);
          }
        }}
      />
    </div>
  );
}
