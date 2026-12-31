import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeProjectRemovalUnconfirmed } from "../../api/vocab-groups.generated.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import type {
  ProjectBackgroundProcess,
  ProjectRemovalAssessment,
  ProjectRemovalRequest,
  ProjectRemovalProgress,
  ProjectRemovalResult,
} from "../../api/types.ts";
import type { ConfirmDestructivePresenter } from "../../platform/interaction/confirm-dialog.ts";
import {
  formatBackgroundCommandWithChat,
  type RunningCommandSummary,
} from "../../session/confirm-chat-delete.ts";
import { CLIENT_NOTICES } from "../../notices/client-notices.generated.ts";
import { clientNoticeError } from "../../notices/client-notices.ts";
import type { NoticeInput } from "../../notices/notice-model.ts";
import { API_ERROR_CODE, MANAGED_FILES_STATE, PROJECT_REMOVAL_CHECK_STATE } from "../../api/vocab.generated.ts";

/** Consecutive unanswered status reads before the outcome is reported as unconfirmed. */
const STATUS_TRANSPORT_RETRIES = 8;

const statusPause = (unanswered: number) =>
  new Promise<void>((resolve) => setTimeout(resolve, Math.min(15_000, 1000 * 2 ** Math.min(unanswered, 4))));

type RemovalClient = Pick<
  LycaonClient,
  "assessProjectRemoval" | "createProjectRemoval" | "getProjectRemoval" | "cancelProjectRemoval"
>;

const MAX_NAMED_DEPENDENTS = 5;

function formatNamedDependents(
  heading: string,
  items: readonly string[] | undefined,
  totalCount?: number,
  limit = MAX_NAMED_DEPENDENTS,
): string[] {
  const names = (items ?? [])
    .map((item) => item.trim())
    .filter((item) => item.length > 0);
  if (names.length === 0) return [];
  const shown = names.slice(0, limit);
  const total = Math.max(names.length, totalCount ?? 0);
  const remaining = total - shown.length;
  const lines = [heading, ...shown.map((name) => `• ${name}`)];
  if (remaining > 0) {
    lines.push(`• and ${remaining} more`);
  }
  return lines;
}

/** One line for a worker whose changes cannot be read and are given up with the folder. */
export function unreadableResultLabel(worker: string): string {
  return `${worker} (its state cannot be read)`;
}

export function forceRemovalMessage(
  result: Pick<ProjectRemovalResult, "documents" | "sessions" | "workers" | "overlays"> & {
    document_paths?: readonly string[];
    session_titles?: readonly string[];
    unreadable_workers?: readonly string[];
    background_processes?: readonly RunningCommandSummary[];
  },
  fallbackProcesses?: readonly RunningCommandSummary[],
): string {
  const bgProcesses = result.background_processes ?? fallbackProcesses ?? [];
  const parts = [
    [result.documents, "open or unsaved file"],
    [result.sessions, "active turn"],
    [result.workers, "worker"],
    [result.overlays, "unmerged worker result"],
    [bgProcesses.length, "background command"],
  ]
    .filter(([count]) => Number(count) > 0)
    .map(([count, label]) => `${count} ${label}${count === 1 ? "" : "s"}`);
  if (parts.length === 0) {
    return "This project is finishing background work that cannot be stopped from here. Continuing will wait for it to finish before deleting the project. You can cancel if you do not want to wait.";
  }
  const summary = `${parts.join(", ")} will be discarded or stopped. Any edits made before removal completes may also be lost. This cannot be undone.`;
  const lines = [
    summary,
    ...formatNamedDependents("Open or unsaved files:", result.document_paths, result.documents),
    ...formatNamedDependents("Active chats:", result.session_titles, result.sessions),
    // Every one is named: the confirmation gives up changes that nobody could look at.
    ...formatNamedDependents(
      "Unmerged worker results:",
      result.unreadable_workers?.map(unreadableResultLabel),
      result.overlays,
      result.unreadable_workers?.length,
    ),
  ];
  if (bgProcesses.length > 0) {
    lines.push(
      bgProcesses.length === 1
        ? "1 background command in this project will stop:"
        : `${bgProcesses.length} background commands in this project will stop:`,
      ...bgProcesses.map((proc) => `• ${formatBackgroundCommandWithChat(proc)}`),
    );
  }
  return lines.join("\n");
}

export type ProjectRemovalOptions = {
  confirmed?: boolean;
};

export function createProjectRemoval(options: {
  client: () => RemovalClient | null;
  confirm: ConfirmDestructivePresenter;
  review: (
    assessment: ProjectRemovalAssessment | null,
    projectId: string,
    backgroundProcesses?: readonly ProjectBackgroundProcess[],
  ) => Promise<string[] | null>;
  prepare: (projectId: string) => Promise<void>;
  retire: (projectId: string) => Promise<void>;
  report: (error: unknown) => void;
  notify: (notice: NoticeInput) => void;
  extensionsChanged: () => void;
  progress?: (
    projectId: string,
    progress: ProjectRemovalProgress | null,
    cancel?: (() => Promise<void>) | null,
  ) => void;
  /** Waits before the next status read; `unanswered` counts consecutive transport gaps. */
  pause?: (unanswered: number) => Promise<void>;
  operationId?: () => string;
}) {
  const active = new Map<string, Promise<void>>();
  // An uncertain transport result keeps its identity for an exact retry.
  const pending = new Map<string, ProjectRemovalRequest>();
  const newID = options.operationId ?? (() => crypto.randomUUID());

  const review = async (
    client: RemovalClient,
    projectId: string,
    opts?: ProjectRemovalOptions,
  ): Promise<{
    request: ProjectRemovalRequest;
    assessment: ProjectRemovalAssessment | null;
    backgroundProcesses: readonly ProjectBackgroundProcess[];
  }> => {
    let assessment: ProjectRemovalAssessment | null = null;
    try {
      assessment = await client.assessProjectRemoval(projectId);
    } catch {
      // Deletion can proceed while keeping extensions.
    }
    const shownBackground: readonly ProjectBackgroundProcess[] =
      assessment?.background_processes ?? [];
    const mayStopCommands = shownBackground.length > 0 ||
      assessment?.background_processes_state === PROJECT_REMOVAL_CHECK_STATE.UNKNOWN;
    const skipReview = Boolean(
      opts?.confirmed && assessment && assessment.extensions.length === 0 && !mayStopCommands,
    );
    const selected = skipReview
      ? []
      : shownBackground.length > 0
        ? await options.review(assessment, projectId, shownBackground)
        : await options.review(assessment, projectId);
    if (selected === null) throw new RemovalCancelled();
    return {
      request: {
        operation_id: newID(),
        assessment_token: assessment?.assessment_token ?? "",
        remove_extensions: selected,
        force: false,
      },
      assessment,
      backgroundProcesses: shownBackground,
    };
  };

  const readStatus = async (client: RemovalClient, projectId: string, operationId: string) => {
    let unanswered = 0;
    for (;;) {
      try {
        return await client.getProjectRemoval(projectId, operationId);
      } catch (cause) {
        if (cause instanceof BackendTransportError && ++unanswered < STATUS_TRANSPORT_RETRIES) {
          await (options.pause ?? statusPause)(unanswered);
          continue;
        }
        const error = clientNoticeError("project_removal_unconfirmed");
        error.cause = cause;
        throw error;
      }
    }
  };

  const execute = async (
    client: RemovalClient,
    projectId: string,
    req: ProjectRemovalRequest,
  ) => {
    pending.set(projectId, req);
    try {
      return await client.createProjectRemoval(projectId, req);
    } catch (error) {
      if (error instanceof LycaonApiError && error.code === API_ERROR_CODE.PROJECT_REMOVAL_ASSESSMENT_CHANGED) {
        pending.delete(projectId);
        throw error;
      }
      if (error instanceof LycaonApiError && !isApiErrorCodeProjectRemovalUnconfirmed(error.code)) {
        pending.delete(projectId);
        throw error;
      }
      // A lost acceptance response gets the same bounded status recovery as accepted work.
      return readStatus(client, projectId, req.operation_id);
    }
  };

  const settle = async (client: RemovalClient, projectId: string, req: ProjectRemovalRequest) => {
    let result = await execute(client, projectId, req);
    let lastProgress = "";
    let canceling = false;
    const cancelRemoval = async () => {
      if (canceling) return;
      try {
        await client.cancelProjectRemoval(projectId, req.operation_id);
        canceling = true;
        if (result.progress?.phase === "preparing") {
          options.progress?.(projectId, result.progress, null);
        }
      } catch (error) {
        options.report(error);
      }
    };
    while (result.progress) {
      const current = JSON.stringify(result.progress);
      if (current !== lastProgress) {
        if (result.progress.phase === "preparing") {
          options.progress?.(projectId, result.progress, canceling ? null : cancelRemoval);
        } else {
          options.progress?.(projectId, result.progress);
        }
      }
      lastProgress = current;
      await (options.pause ?? statusPause)(0);
      result = await readStatus(client, projectId, req.operation_id);
    }
    return result;
  };

  const remove = async (
    projectId: string,
    opts?: ProjectRemovalOptions,
  ): Promise<void> => {
    const client = options.client();
    if (!client) {
      options.report(clientNoticeError("offline"));
      return;
    }
    try {
      let request = pending.get(projectId);
      if (!request) {
        await options.prepare(projectId);
        const reviewed = await review(client, projectId, opts);
        request = reviewed.request;
      }
      let result = await settle(client, projectId, request);
      while (result.failure_code === "root_busy") {
        pending.delete(projectId);
        const hasListedDependents =
          result.documents > 0 ||
          result.sessions > 0 ||
          result.workers > 0 ||
          result.overlays > 0 ||
          (result.background_processes?.length ?? 0) > 0;
        const force = await options.confirm({
          title: "Delete project",
          message: forceRemovalMessage(result, []),
          okLabel: hasListedDependents ? "Delete anyway" : "Wait and delete",
        });
        if (!force) return;
        const dependentsDigest = result.dependents_digest?.trim();
        if (!dependentsDigest) {
          break;
        }
        request = {
          ...request,
          force: true,
          dependents_digest: dependentsDigest,
          operation_id: newID(),
        };
        result = await settle(client, projectId, request);
      }
      pending.delete(projectId);
      const cleanupRefreshesExtensions = {
        not_requested: false,
        removed: true,
        retained: false,
        failed: true,
        interrupted: true,
      } as const satisfies Record<typeof result.cleanup_state, boolean>;
      if (cleanupRefreshesExtensions[result.cleanup_state]) {
        options.extensionsChanged();
      }
      if (result.project_state === "deleted") {
        try {
          await options.retire(projectId);
        } catch (error) {
          options.report(error);
        }
      }
      const managedFilesMessage =
        result.managed_files_state === MANAGED_FILES_STATE.PENDING && result.project_state === "deleted"
          ? "The project was removed. Cleanup of its managed files is pending."
          : result.managed_files_state === MANAGED_FILES_STATE.RETAINED && result.project_state === "deleted"
            ? "The project was removed. Its managed files could not be identified for cleanup."
            : "";
      if (result.failure_code === "project_removal_canceled") {
        options.notify({
          code: "project_removal_canceled",
          title: "Project deletion canceled",
          message: result.reason || "Project deletion was canceled.",
          severity: "info",
        });
      } else if (result.reason || managedFilesMessage || result.project_state !== "deleted") {
        const copy = CLIENT_NOTICES.project_removal_incomplete;
        options.notify({
          code: "project_removal_incomplete",
          title: copy.title,
          message: [result.reason, managedFilesMessage].filter(Boolean).join(" ") || copy.message,
          severity: result.project_state === "deleted" ? "warning" : "error",
        });
      }
    } catch (error) {
      if (!(error instanceof RemovalCancelled)) options.report(error);
    } finally {
      options.progress?.(projectId, null);
    }
  };

  let queue = Promise.resolve();
  return (projectId: string, opts?: ProjectRemovalOptions): Promise<void> => {
    const existing = active.get(projectId);
    if (existing) return existing;
    const task = queue.then(() => remove(projectId, opts)).finally(() => active.delete(projectId));
    active.set(projectId, task);
    queue = task.catch(() => undefined);
    return task;
  };
}

class RemovalCancelled extends Error {}
