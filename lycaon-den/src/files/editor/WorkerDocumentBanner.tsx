import { Show, createSignal, onCleanup } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { ProjectRoot } from "../../api/types.ts";
import { WORKER_WORKSPACE_STATE } from "../../api/vocab.generated.ts";
import { addToChat } from "../../chat/composer/add-to-chat.ts";
import { DenButton } from "../../components/primitives/DenButton.tsx";
import { writeClipboardText } from "../../utils/clipboard.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import {
  markFilesBufferLoading,
  setFilesBufferWorkerIncarnation,
} from "../documents/project-files-buffer-io.ts";
import {
  formatWorkerCopyPath,
  restoreSubstitutedCountCopy,
  restoreUnavailableCountCopy,
  restoreWorkerWorkspace,
  workerDocumentChangeStatusCopy,
  workerFileChangeFact,
  workerRestoreState,
  workerWorkspaceDescriptor,
  workerWorkspaceLabel,
  workerWorkspaceRoot,
} from "../source/worker-workspaces.ts";

export type WorkerDocumentBannerProps = {
  projectId: string;
  sessionId?: string;
  client?: LycaonClient | null;
  buffer: FileBuffer;
  roots: readonly ProjectRoot[];
  onOpenProjectFile?: () => void;
  onOpenWorker?: (workerId: string) => void;
  onReload?: () => void;
};

/** Read-only document chrome for files in a worker's own copy of the project. */
export function WorkerDocumentBanner(props: WorkerDocumentBannerProps) {
  const [copiedPath, setCopiedPath] = createSignal(false);
  let copiedTimer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;
  onCleanup(() => {
    disposed = true;
    if (copiedTimer) clearTimeout(copiedTimer);
  });

  const wsKey = () => props.buffer?.workspaceKey?.trim() ?? "";
  const restore = () => workerRestoreState(props.projectId, wsKey());
  const restoring = () => restore().restoring;
  const restoreError = () => restore().error;
  const restoreReport = () => restore().report;
  const descriptor = () => workerWorkspaceDescriptor(props.projectId, wsKey());
  const wsRoot = () => workerWorkspaceRoot(props.projectId, wsKey(), props.buffer?.rootId);
  const workerLabel = () =>
    props.buffer?.workerLabel?.trim() || workerWorkspaceLabel(descriptor());
  const displayPrefix = () =>
    props.buffer?.workerDisplayPrefix ?? wsRoot()?.display_prefix ?? "";
  const workerId = () => {
    const current = descriptor();
    return (current ? current.binding_job_id : props.buffer?.jobId)?.trim() ?? "";
  };
  const projectHasRoot = () =>
    props.roots.some((root) => root.id === props.buffer?.rootId);
  const fault = () => props.buffer?.workerFault ?? null;
  const liveFileFact = () => {
    const desc = descriptor();
    if (fault() || (desc && desc.state !== WORKER_WORKSPACE_STATE.READY)) return undefined;
    if (desc?.incarnation && props.buffer?.incarnation && desc.incarnation !== props.buffer.incarnation) {
      return undefined;
    }
    return workerFileChangeFact(props.projectId, wsKey(), props.buffer?.rootId, props.buffer?.path);
  };
  const changeStatus = () => {
    const fact = liveFileFact();
    return workerDocumentChangeStatusCopy({
      workerChange: fact !== undefined ? fact.workerChange : props.buffer?.workerChange,
      renamedFrom: fact !== undefined ? fact.renamedFrom : props.buffer?.workerRenamedFrom,
      changesUnavailable:
        fact !== undefined
          ? (fact.changesUnavailable ?? descriptor()?.changes_unavailable)
          : (props.buffer?.workerChangesUnavailable ?? descriptor()?.changes_unavailable),
      changeStatusKnown: fact !== undefined ? true : Boolean(props.buffer?.workerChangeKnown),
      workspaceState: descriptor()?.state,
      hasFault: Boolean(fault()),
    });
  };

  const handleCopyPath = () => {
    void writeClipboardText(formatWorkerCopyPath(workerLabel(), displayPrefix(), props.buffer.path)).then(
      () => {
        if (disposed) return;
        setCopiedPath(true);
        if (copiedTimer) clearTimeout(copiedTimer);
        copiedTimer = setTimeout(() => setCopiedPath(false), 1400);
      },
      () => undefined,
    );
  };

  const handleAddProjectFile = () => {
    if (!projectHasRoot()) return;
    void addToChat({
      kind: "path-file",
      projectId: props.projectId,
      rootId: props.buffer.rootId,
      path: props.buffer.path,
      name: props.buffer.name,
    });
  };

  const handleReopen = () => {
    const nextIncarnation = descriptor()?.incarnation;
    setFilesBufferWorkerIncarnation(props.projectId, props.buffer.key, nextIncarnation);
    if (props.onReload) props.onReload();
    else markFilesBufferLoading(props.projectId, props.buffer.key);
  };

  const handleRestore = async () => {
    const client = props.client;
    const sessionId = props.sessionId?.trim();
    const key = wsKey();
    if (!client || !sessionId || !key) return;
    try {
      const result = await restoreWorkerWorkspace(client, props.projectId, sessionId, key);
      setFilesBufferWorkerIncarnation(props.projectId, props.buffer.key, result.incarnation);
      if (props.onReload) props.onReload();
      else markFilesBufferLoading(props.projectId, props.buffer.key);
    } catch {
      // Shared restore state surfaces the error inline in both tree row and banner.
    }
  };

  return (
    <Show when={Boolean(wsKey())}>
      <div
        class="den-files-editor__worker-banner"
        data-testid="files-editor-worker-banner"
        data-workspace-key={wsKey()}
        data-worker-fault={fault() ?? undefined}
      >
        <div class="den-files-editor__worker-banner-info">
          <span class="den-files-editor__worker-label" data-testid="files-editor-worker-label">
            {workerLabel()} · read-only
          </span>
          <Show when={Boolean(changeStatus())}>
            <span class="den-files-editor__worker-status" data-testid="files-editor-worker-change-status">
              {changeStatus()}
            </span>
          </Show>
          <Show when={workerId() && props.onOpenWorker && (restoreReport()?.unavailableFiles.length ?? 0) > 0}>
            <button
              type="button"
              class="den-files-tree__worker-link"
              data-testid="files-editor-worker-restore-unavailable"
              onClick={() => {
                props.onOpenWorker?.(workerId());
              }}
            >
              {restoreUnavailableCountCopy(restoreReport()?.unavailableFiles.length ?? 0)}
            </button>
          </Show>
          <Show when={workerId() && props.onOpenWorker && (restoreReport()?.substitutedFiles.length ?? 0) > 0}>
            <button
              type="button"
              class="den-files-tree__worker-link"
              data-testid="files-editor-worker-restore-substituted"
              onClick={() => {
                props.onOpenWorker?.(workerId());
              }}
            >
              {restoreSubstitutedCountCopy(restoreReport()?.substitutedFiles.length ?? 0)}
            </button>
          </Show>
        </div>
        <div class="den-files-editor__worker-banner-actions">
          <DenButton
            variant="ghost"
            compact
            data-testid="files-editor-worker-copy-path"
            onClick={handleCopyPath}
          >
            {copiedPath() ? "Copied" : "Copy path"}
          </DenButton>
          <Show when={workerId() && props.onOpenWorker}>
            <DenButton
              variant="ghost"
              compact
              data-testid="files-editor-worker-open-worker"
              onClick={() => props.onOpenWorker?.(workerId())}
            >
              Open worker
            </DenButton>
          </Show>
          <Show when={projectHasRoot() && props.onOpenProjectFile}>
            <DenButton
              variant="ghost"
              compact
              data-testid="files-editor-worker-open-project"
              onClick={() => props.onOpenProjectFile?.()}
            >
              Open project file
            </DenButton>
          </Show>
          <Show when={projectHasRoot()}>
            <DenButton
              variant="ghost"
              compact
              data-testid="files-editor-worker-add-project"
              onClick={handleAddProjectFile}
            >
              Add project file to chat
            </DenButton>
          </Show>
        </div>
      </div>
      <Show when={fault() === "replaced"}>
        <div class="den-files-editor__conflict" role="status" data-testid="files-editor-worker-stale">
          <span class="flex-1">Out of date</span>
          <DenButton
            variant="primary"
            compact
            data-testid="files-editor-worker-reopen"
            onClick={handleReopen}
          >
            Reopen
          </DenButton>
        </div>
      </Show>
      <Show when={fault() === "cleared"}>
        <div class="den-files-editor__conflict" role="status" data-testid="files-editor-worker-cleared">
          <span class="flex-1">
            {restoring() ? "Restoring…" : restoreError() ?? "Cleared to save space"}
          </span>
          <Show when={!restoring()}>
            <DenButton
              variant="primary"
              compact
              data-testid="files-editor-worker-restore"
              onClick={() => void handleRestore()}
            >
              {restoreError() ? "Try again" : "Restore"}
            </DenButton>
          </Show>
        </div>
      </Show>
      <Show when={fault() === "gone"}>
        <div class="den-files-editor__conflict" role="status" data-testid="files-editor-worker-gone">
          <span class="flex-1">No longer available</span>
          <Show when={projectHasRoot() && props.onOpenProjectFile}>
            <DenButton
              variant="ghost"
              compact
              data-testid="files-editor-worker-gone-open-project"
              onClick={() => props.onOpenProjectFile?.()}
            >
              Open project file
            </DenButton>
          </Show>
        </div>
      </Show>
      <Show when={fault() === "volume_unavailable"}>
        <div class="den-files-editor__conflict" role="status" data-testid="files-editor-worker-volume-unavailable">
          <span class="flex-1">Drive not connected</span>
          <DenButton
            variant="primary"
            compact
            data-testid="files-editor-worker-retry"
            onClick={handleReopen}
          >
            Try again
          </DenButton>
        </div>
      </Show>
    </Show>
  );
}
