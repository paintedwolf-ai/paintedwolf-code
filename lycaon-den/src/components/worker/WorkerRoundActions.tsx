import { For, Show, createMemo, createSignal } from "solid-js";
import type {
  WorkerHistoryRound,
  WorkerSummaryMeta,
  WorkerTask,
} from "../../api/types.ts";
import {
  basenameOfPath,
  longestMatchingRoot,
  relativeUnderRoot,
  resolveProjectFile,
  type ResolveProjectRoot,
} from "../../api/project-path.ts";
import { addToChat } from "../../chat/composer/add-to-chat.ts";
import type { ChatDestination } from "../../chat/composer/shared-composer-document.ts";
import { workerShowsAcceptedBranchEdits } from "../../chat/worker/worker-branch-model.ts";
import { workerReviewedResultHandle } from "../../chat/worker/worker-evidence-model.ts";
import { copyTextToClipboard } from "../../utils/clipboard.ts";
import { openSourceLocation } from "../../platform/navigation/open-source.ts";
import { WorkerSummarySection } from "./WorkerSummarySection.tsx";

type ChangedPathEntry = {
  rawPath: string;
  projectRootId?: string;
  relativePath?: string;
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
  if (roots.length > 0) {
    const resolved = resolveProjectFile({ roots }, rawPath);
    if (!("error" in resolved)) {
      const root = longestMatchingRoot(resolved.absolutePath, roots);
      const rel = root ? relativeUnderRoot(resolved.absolutePath, root.path) : null;
      if (root && rel != null) {
        return {
          rawPath,
          projectRootId: root.id,
          relativePath: rel,
          basename: basenameOfPath(rel === "." ? root.path : rel),
        };
      }
    }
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
    props.rounds.length > 0
      ? props.rounds[props.rounds.length - 1]!.ordinal
      : props.worker.round;

  const isLatestRound = () =>
    !props.selectedRound || props.selectedRound.ordinal === latestOrdinal();

  const projectId = () => props.worker.project_id?.trim() || "";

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
          <p class="den-worker-round-summary-text" data-testid="worker-selected-round-summary">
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
                  <Show when={projectId() && entry.projectRootId && entry.relativePath != null}>
                    <button
                      type="button"
                      class="den-worker-history-action"
                      data-testid="worker-changed-path-add-to-chat"
                      aria-label={`Add ${entry.basename} to chat`}
                      onClick={() => {
                        void addToChat(
                          {
                            kind: "path-file",
                            projectId: projectId(),
                            rootId: entry.projectRootId!,
                            path: entry.relativePath!,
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
                          void openSourceLocation({
                            projectId: projectId(),
                            rootId: entry.projectRootId!,
                            path: entry.relativePath!,
                            intent: "permanent",
                            focus: true,
                          });
                        }}
                      >
                        Open merged file
                      </button>
                    </Show>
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
