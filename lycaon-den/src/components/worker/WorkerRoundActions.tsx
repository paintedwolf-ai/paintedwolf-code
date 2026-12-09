import { For, Show, createMemo, createSignal } from "solid-js";
import type {
  WorkerHistoryRound,
  WorkerSummaryMeta,
  WorkerTask,
} from "../../api/types.ts";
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
import { workerReviewedResultHandle } from "../../chat/worker/worker-evidence-model.ts";
import { copyTextToClipboard } from "../../utils/clipboard.ts";
import { openFilesSurface } from "../../platform/navigation/open-files-surface.ts";
import { openSourceLocation } from "../../platform/navigation/open-source.ts";
import { setProjectFilesRevealRequest } from "../../files/tree/project-files-reveal.ts";
import { WorkerSummarySection } from "./WorkerSummarySection.tsx";

type ChangedPathEntry = {
  rawPath: string;
  resolved?: ResolvedProjectAttachmentPath;
  basename: string;
};

function collectChangedPaths(
  worker: WorkerTask,
  selectedRound: WorkerHistoryRound | undefined,
  isLatestRound: boolean,
): string[] {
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
  if (selectedRound) {
    pushAll(selectedRound.result?.change_report?.changed_paths);
    pushAll(selectedRound.result?.completion_report?.files_modified);
  }
  if (!selectedRound || isLatestRound) {
    pushAll(worker.touched_paths);
    pushAll(worker.result?.change_report?.changed_paths);
    pushAll(worker.result?.completion_report?.files_modified);
  }
  return out;
}

function resolveChangedPathEntry(
  rawPath: string,
  roots: readonly ResolveProjectRoot[],
): ChangedPathEntry {
  const resolved = resolveProjectAttachmentPath(rawPath, roots);
  if (resolved) {
    return { rawPath, resolved, basename: resolved.basename };
  }
  return { rawPath, basename: basenameOfPath(rawPath) };
}

type Props = {
  worker: WorkerTask;
  rounds: readonly WorkerHistoryRound[];
  selectedRound?: WorkerHistoryRound;
  onSelectRound: (ordinal: number) => void;
  summaryMeta?: WorkerSummaryMeta;
  hasEvidence: boolean;
  onOpenEvidence: () => void;
  rootRefs?: readonly ResolveProjectRoot[];
  chatDestination?: ChatDestination;
};

/** Selected-round controls, summary, changed-path actions, and reviewer subject checkpoint. */
export function WorkerRoundActions(props: Props) {
  const [reviewedCheckpointOpen, setReviewedCheckpointOpen] = createSignal(false);

  const selectedJobId = () =>
    props.selectedRound?.worker_id?.trim() || props.worker.id.trim();

  const latestOrdinal = () =>
    props.rounds[props.rounds.length - 1]?.ordinal ?? props.worker.round;

  const isLatestRound = () =>
    !props.selectedRound || props.selectedRound.ordinal === latestOrdinal();

  const projectId = () => props.worker.project_id?.trim() || "";

  // Write-scope workers get a private workspace; the rest read project files.
  const hasPrivateWorkspace = () => props.worker.scope?.mode === "write";

  const primaryRoot = () =>
    props.rootRefs?.find((root) => root.is_primary) ?? props.rootRefs?.[0];

  const showInFiles = () => {
    const pid = projectId();
    if (!pid) return;
    if (hasPrivateWorkspace()) {
      setProjectFilesRevealRequest({
        projectId: pid,
        worker: { recordId: props.worker.worker_record_id, jobId: props.worker.id },
      });
    } else {
      const root = primaryRoot();
      if (!root) return;
      setProjectFilesRevealRequest({ projectId: pid, rootId: root.id, path: ".", isDir: true });
    }
    openFilesSurface({ kind: "stage", projectId: pid });
  };

  const canShowInFiles = () =>
    Boolean(projectId()) && (hasPrivateWorkspace() || (!reviewedHandle() && primaryRoot()));

  const isPromoted = () => {
    if (props.selectedRound?.result_disposition === "landed") return true;
    return isLatestRound() && workerShowsAcceptedBranchEdits(props.worker);
  };

  const reviewedHandle = () =>
    props.selectedRound?.review_of?.trim() ||
    workerReviewedResultHandle(props.summaryMeta, props.worker);

  const selectedSummaryText = () =>
    props.summaryMeta?.envelope?.trim() ||
    props.selectedRound?.result?.summary?.trim() ||
    props.selectedRound?.failure?.message?.trim() ||
    "";

  const changedPaths = createMemo<ChangedPathEntry[]>(() => {
    const raw = collectChangedPaths(props.worker, props.selectedRound, isLatestRound());
    const refs = props.rootRefs ?? [];
    return raw.map((p) => resolveChangedPathEntry(p, refs));
  });

  return (
    <div class="den-worker-round-actions" data-testid="worker-round-actions">
      <Show when={props.rounds.length > 0}>
        <div class="den-worker-round-selector" role="group" aria-label="Worker rounds">
          <For each={props.rounds}>
            {(round) => (
              <button
                type="button"
                class="den-worker-history-action"
                data-testid={`worker-round-select-${round.ordinal}`}
                aria-pressed={props.selectedRound?.ordinal === round.ordinal ? "true" : "false"}
                onClick={() => props.onSelectRound(round.ordinal)}
              >
                Round {round.ordinal}
              </button>
            )}
          </For>
        </div>
      </Show>

      <div class="den-worker-detail-toolbar">
        <Show when={canShowInFiles()}>
          <Show when={!hasPrivateWorkspace()}>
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
        <Show when={selectedJobId()}>
          {(jobId) => (
            <button
              type="button"
              class="den-worker-history-action"
              data-testid="worker-detail-copy-job-id"
              onClick={() => void copyTextToClipboard(jobId())}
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
            onClick={() => props.onOpenEvidence()}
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

      <Show when={selectedSummaryText()}>
        {(text) => (
          <p class="den-worker-history-body" data-testid="worker-selected-round-summary">
            {text()}
          </p>
        )}
      </Show>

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
    </div>
  );
}
