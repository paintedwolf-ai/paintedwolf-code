import { For, Show, createMemo, createSignal } from "solid-js";
import type { WorkerHistoryRound, WorkerTask } from "../../api/types.ts";
import {
  basenameOfPath,
  type ResolveProjectRoot,
} from "../../api/project-path.ts";
import {
  addToChat,
  resolveProjectAttachmentPath,
  type ResolvedProjectAttachmentPath,
} from "../../chat/composer/add-to-chat.ts";
import type { ChatDestination } from "../../chat/composer/shared-composer-document.ts";
import { workerShowsAcceptedBranchEdits } from "../../chat/worker/worker-branch-model.ts";
import { workerRoundReviewedHandle } from "../../chat/worker/worker-evidence-model.ts";
import { matchesWorkerIdentity, workerJobRef } from "../../chat/worker/worker-identity.ts";
import { copyToClipboard } from "../../utils/clipboard.ts";
import { openFilesSurface } from "../../platform/navigation/open-files-surface.ts";
import { openSourceLocation } from "../../platform/navigation/open-source.ts";
import { setProjectFilesRevealRequest } from "../../files/tree/project-files-reveal.ts";
import { WorkerSummarySection } from "./WorkerSummarySection.tsx";
import { TASK_SCOPE_MODE, WORKER_RESULT_DISPOSITION, WORKER_WORKSPACE_KIND } from "../../api/vocab.generated.ts";

type ChangedPathEntry = {
  rawPath: string;
  resolved?: ResolvedProjectAttachmentPath;
  basename: string;
};

/** The round's own changed paths; the drawer's job also contributes its live and settled paths. */
function collectChangedPaths(worker: WorkerTask, round: WorkerHistoryRound, isDrawerJob: boolean): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const pushAll = (items?: readonly string[]) => {
    if (!items) return;
    for (const raw of items) {
      const trimmed = raw.trim();
      if (!trimmed || seen.has(trimmed)) continue;
      seen.add(trimmed);
      out.push(trimmed);
    }
  };
  pushAll(round.result?.change_report?.changed_paths);
  pushAll(round.result?.completion_report?.files_modified);
  if (isDrawerJob) {
    pushAll(worker.touched_paths);
    pushAll(worker.result?.change_report?.changed_paths);
    pushAll(worker.result?.completion_report?.files_modified);
  }
  return out;
}

function resolveChangedPathEntry(
  rawPath: string,
  roots: readonly ResolveProjectRoot[],
  activeRootId?: string,
): ChangedPathEntry {
  const resolved = resolveProjectAttachmentPath(rawPath, roots, activeRootId);
  if (resolved) {
    return { rawPath, resolved, basename: resolved.basename };
  }
  return { rawPath, basename: basenameOfPath(rawPath) };
}

type Props = {
  worker: WorkerTask;
  round: WorkerHistoryRound;
  hasEvidence: boolean;
  onOpenEvidence: (round: WorkerHistoryRound) => void;
  rootRefs?: readonly ResolveProjectRoot[];
  chatDestination?: ChatDestination;
};

/** One History round's actions: its job, evidence, reviewed checkpoint, workspace and changed paths. */
export function WorkerRoundEntryActions(props: Props) {
  const [reviewedCheckpointOpen, setReviewedCheckpointOpen] = createSignal(false);

  const jobId = () => props.round.worker_id.trim();

  // The live worker row describes one job; its round is found by job ID.
  const isDrawerJob = () => matchesWorkerIdentity(props.worker, workerJobRef(jobId()));

  const projectId = () => props.worker.project_id?.trim() || "";

  const workspaceKind = () => props.worker.workspace_kind;

  // The host reports where a job works; only project-reading jobs show
  // "Uses project files" and reveal the primary root.
  const usesProjectFiles = () => workspaceKind() === WORKER_WORKSPACE_KIND.PROJECT;

  // Only write workers with their own folder have a Files entry to reveal;
  // isolated read-only jobs, reviewers, and unreadable jobs omit both the line
  // and the button.
  const hasFilesWorkspace = () =>
    workspaceKind() === WORKER_WORKSPACE_KIND.OWN_FOLDER &&
    props.worker.scope?.mode === TASK_SCOPE_MODE.WRITE;

  const primaryRoot = () =>
    props.rootRefs?.find((root) => root.is_primary) ?? props.rootRefs?.[0];

  const reviewedHandle = () => workerRoundReviewedHandle(props.round, props.worker);

  const showInFiles = () => {
    const pid = projectId();
    if (!pid) return;
    if (hasFilesWorkspace()) {
      setProjectFilesRevealRequest({
        projectId: pid,
        worker: { recordId: props.worker.worker_record_id, jobId: props.worker.id },
      });
    } else if (usesProjectFiles()) {
      const root = primaryRoot();
      if (!root) return;
      setProjectFilesRevealRequest({ projectId: pid, rootId: root.id, path: ".", isDir: true });
    } else {
      return;
    }
    openFilesSurface({ kind: "stage", projectId: pid });
  };

  // The workspace is bound to the live job, so only its round reveals it.
  const canShowInFiles = () =>
    isDrawerJob() &&
    Boolean(projectId()) &&
    (hasFilesWorkspace() || (usesProjectFiles() && Boolean(primaryRoot())));

  const isPromoted = () =>
    props.round.result_disposition === WORKER_RESULT_DISPOSITION.LANDED ||
    (isDrawerJob() && workerShowsAcceptedBranchEdits(props.worker));

  const changedPaths = createMemo<ChangedPathEntry[]>(() => {
    const raw = collectChangedPaths(props.worker, props.round, isDrawerJob());
    const refs = props.rootRefs ?? [];
    return raw.map((p) => resolveChangedPathEntry(p, refs, props.worker.workspace_root_id));
  });

  return (
    <>
      <div
        class="den-worker-round-actions"
        role="group"
        aria-label={`Round ${props.round.ordinal} actions`}
        data-testid="worker-round-actions"
      >
        <Show when={canShowInFiles()}>
          <Show when={usesProjectFiles()}>
            <span class="den-worker-detail-scope" data-testid="worker-detail-uses-project-files">
              Uses project files
            </span>
          </Show>
          <button
            type="button"
            class="den-worker-history-action"
            data-testid="worker-detail-show-in-files"
            onClick={showInFiles}
          >
            Show in Files
          </button>
        </Show>
        <Show when={jobId()}>
          {(id) => (
            <button
              type="button"
              class="den-worker-history-action"
              data-testid="worker-detail-copy-job-id"
              onClick={() => void copyToClipboard(id())}
            >
              Copy job ID
            </button>
          )}
        </Show>
        <Show when={props.hasEvidence}>
          <button
            type="button"
            class="den-worker-history-action"
            data-testid="worker-detail-open-evidence"
            onClick={() => props.onOpenEvidence(props.round)}
          >
            Open evidence
          </button>
        </Show>
        <Show when={reviewedHandle()}>
          {(handle) => (
            <button
              type="button"
              class="den-worker-history-action"
              data-testid="worker-open-reviewed-checkpoint"
              aria-expanded={reviewedCheckpointOpen() ? "true" : "false"}
              onClick={() => setReviewedCheckpointOpen((open) => !open)}
            >
              {reviewedCheckpointOpen() ? "Hide reviewed checkpoint" : "Open reviewed checkpoint"}
              <span class="sr-only"> {handle()}</span>
            </button>
          )}
        </Show>
      </div>

      <Show when={reviewedHandle() && reviewedCheckpointOpen()}>
        <WorkerSummarySection
          inline
          resultHandle={reviewedHandle}
          projectId={() => projectId() || undefined}
        />
      </Show>

      <Show when={changedPaths().length > 0}>
        <section class="den-worker-changed-paths" data-testid="worker-changed-paths">
          <h4 class="den-worker-transcript-coordination-heading">Changed paths</h4>
          <ul class="den-worker-history-list">
            <For each={changedPaths()}>
              {(entry) => (
                <li
                  class="den-worker-changed-path-item"
                  data-testid="worker-changed-path"
                  data-path={entry.rawPath}
                >
                  <span class="den-worker-changed-path-label">{entry.rawPath}</span>
                  <Show when={projectId() && entry.resolved ? entry.resolved : undefined}>
                    {(resolved) => (
                      <>
                        <button
                          type="button"
                          class="den-worker-history-action"
                          data-testid="worker-changed-path-add-to-chat"
                          aria-label={`Add ${entry.basename} to chat`}
                          onClick={() => {
                            const target = resolved();
                            void addToChat(
                              {
                                kind: "path-file",
                                projectId: projectId(),
                                rootId: target.rootId,
                                path: target.relativePath,
                                name: entry.basename,
                              },
                              { destination: props.chatDestination },
                            );
                          }}
                        >
                          Add to chat
                        </button>
                        <Show when={isPromoted()}>
                          <button
                            type="button"
                            class="den-worker-history-action"
                            data-testid="worker-changed-path-open-merged"
                            aria-label={`Open merged file ${entry.basename}`}
                            onClick={() => {
                              const target = resolved();
                              void openSourceLocation({
                                projectId: projectId(),
                                rootId: target.rootId,
                                path: target.relativePath,
                                intent: "permanent",
                                focus: true,
                              });
                            }}
                          >
                            Open merged file
                          </button>
                        </Show>
                      </>
                    )}
                  </Show>
                </li>
              )}
            </For>
          </ul>
        </section>
      </Show>
    </>
  );
}
