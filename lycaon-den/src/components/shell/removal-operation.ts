import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { ProjectRemovalProgress, ProjectRemovalRequest, ProjectRemovalResult } from "../../api/types.ts";
import { isApiErrorCodeProjectRemovalUnconfirmed } from "../../api/vocab-groups.generated.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { clientNoticeError } from "../../notices/client-notices.ts";
import type { ClientNoticeKind } from "../../notices/client-notices.generated.ts";
import type { NoticeInput } from "../../notices/notice-model.ts";
import { mergedFilesNotice } from "./removal-question.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import type { ConfirmDestructivePresenter, ConfirmDestructiveRequest } from "../../platform/interaction/confirm-dialog.ts";
import { sameRunningCommandList, type RunningCommandSummary } from "../../session/confirm-chat-delete.ts";

/** Consecutive unanswered status reads before the outcome is reported as unconfirmed. */
const STATUS_TRANSPORT_RETRIES = 8;

const statusPause = (unanswered: number) =>
  new Promise<void>((resolve) => setTimeout(resolve, Math.min(15_000, 1000 * 2 ** Math.min(unanswered, 4))));

export type RemovalClient = Pick<LycaonClient, "createProjectRemoval" | "getProjectRemoval"> &
  Partial<Pick<LycaonClient, "listProjectBackgroundProcesses">>;

export type RemovalTiming = {
  /** Waits before the next status read; `unanswered` counts consecutive transport gaps. */
  pause?: (unanswered: number) => Promise<void>;
  operationId?: () => string;
};

/** A whole project, or one of its folders. */
type RemovalSubject = {
  projectId: string;
  /** A folder is always sent by its id, so that a missing one can never mean the project. */
  target: { kind: "project" } | { kind: "folder"; rootId: string };
  /** Builds the first request; skipped when the outcome of an earlier removal is found. */
  begin: () => Promise<Omit<ProjectRemovalRequest, "operation_id" | "root_id">>;
  question: (
    result: ProjectRemovalResult,
    commands: readonly RunningCommandSummary[],
    kept: boolean,
  ) => ConfirmDestructiveRequest;
  /** Commands the person saw before the first attempt. */
  reviewedCommands?: () => readonly RunningCommandSummary[] | undefined;
  /** Whether a running command belongs to the subject, given those already shown. */
  owns?: (command: RunningCommandSummary, shown: readonly RunningCommandSummary[]) => boolean;
  progress?: (progress: ProjectRemovalProgress) => void;
  unconfirmed: ClientNoticeKind;
};

export async function runningCommands(client: RemovalClient, projectId: string) {
  if (typeof client.listProjectBackgroundProcesses !== "function") return null;
  try {
    const { processes } = await client.listProjectBackgroundProcesses(projectId);
    return (processes ?? []).filter((process) => process.running);
  } catch {
    return null;
  }
}

function isUnknownRemoval(error: unknown): boolean {
  const cause = error instanceof Error ? error.cause : undefined;
  return cause instanceof LycaonApiError &&
    (cause.code === API_ERROR_CODE.PROJECT_REMOVAL_NOT_FOUND || cause.code === API_ERROR_CODE.PROJECT_NOT_FOUND);
}

/**
 * Accepts a removal, reads it until it settles, and asks the person again while
 * work keeps the subject. Resolves to null when the person keeps it.
 */
export function createRemovalOperation(options: RemovalTiming & {
  confirm: ConfirmDestructivePresenter;
  notify: (notice: NoticeInput) => void;
  /** Runs one attempt apart from other changes of the project's folders. */
  exclusive?: <T>(attempt: () => Promise<T>) => Promise<T>;
}) {
  // Removals whose outcome could not be read. The next attempt looks for it and
  // never sends the request again: what it would end may have changed since.
  const pending = new Map<string, { operationId: string; told: Set<string> }>();
  const newID = options.operationId ?? (() => crypto.randomUUID());
  const pause = options.pause ?? statusPause;
  const exclusive = options.exclusive ?? (<T>(attempt: () => Promise<T>) => attempt());

  return async (client: RemovalClient, subject: RemovalSubject): Promise<ProjectRemovalResult | null> => {
    const { projectId, target } = subject;
    const key = target.kind === "folder" ? `${projectId}/${target.rootId}` : projectId;

    const open = pending.get(key);
    const told = open?.told ?? new Set<string>();
    const reportUnseenFiles = (result: ProjectRemovalResult) => {
      const notice = mergedFilesNotice(result.merged_files, told);
      if (notice) options.notify(notice);
    };

    const readStatus = async (operationId: string) => {
      let unanswered = 0;
      for (;;) {
        try {
          return await client.getProjectRemoval(projectId, operationId);
        } catch (cause) {
          if (cause instanceof BackendTransportError && ++unanswered < STATUS_TRANSPORT_RETRIES) {
            await pause(unanswered);
            continue;
          }
          const error = clientNoticeError(subject.unconfirmed);
          error.cause = cause;
          throw error;
        }
      }
    };

    const follow = async (accepted: ProjectRemovalResult) => {
      let result = accepted;
      let lastProgress = "";
      // The host answers with the removal that already runs for the same subject.
      const operationId = accepted.operation_id;
      if (result.progress) pending.set(key, { operationId, told });
      while (result.progress) {
        const current = JSON.stringify(result.progress);
        if (current !== lastProgress) subject.progress?.(result.progress);
        lastProgress = current;
        await pause(0);
        result = await readStatus(operationId);
      }
      pending.delete(key);
      return result;
    };

    const accept = async (request: ProjectRemovalRequest) => {
      pending.set(key, { operationId: request.operation_id, told });
      try {
        return await client.createProjectRemoval(projectId, request);
      } catch (error) {
        if (error instanceof LycaonApiError && !isApiErrorCodeProjectRemovalUnconfirmed(error.code)) {
          pending.delete(key);
          throw error;
        }
        // A lost acceptance response gets the same bounded status recovery as accepted work.
        return readStatus(request.operation_id);
      }
    };

    const settle = async (request: ProjectRemovalRequest) => follow(await accept(request));

    /** Returns null only when the host has no record of this removal. */
    const earlier = async (operationId: string) => {
      try {
        return await follow(await readStatus(operationId));
      } catch (error) {
        if (!isUnknownRemoval(error)) throw error;
        pending.delete(key);
        return null;
      }
    };

    /** Asks again whenever the running commands changed while the question was open. */
    const confirmed = async (result: ProjectRemovalResult, kept: boolean) => {
      let shown: readonly RunningCommandSummary[] =
        result.background_processes ?? subject.reviewedCommands?.() ?? [];
      for (;;) {
        if (!(await options.confirm(subject.question(result, shown, kept)))) return false;
        const live = await runningCommands(client, projectId);
        const current = shown;
        const affected = live?.filter((command) => subject.owns?.(command, current) ?? true);
        if (!affected || sameRunningCommandList(shown, affected)) return true;
        shown = affected;
      }
    };

    if (open) {
      const previous = await exclusive(() => earlier(open.operationId));
      if (previous) {
        // A failed stop can leave files changed even if the person cancels the next attempt.
        reportUnseenFiles(previous);
        if (previous.failure_code !== API_ERROR_CODE.ROOT_BUSY) return previous;
      }
      told.clear();
    }
    const root = target.kind === "folder" ? { root_id: target.rootId } : {};
    let request: ProjectRemovalRequest = { ...(await subject.begin()), operation_id: newID(), ...root };
    let result = await exclusive(() => settle(request));
    while (result.failure_code === API_ERROR_CODE.ROOT_BUSY) {
      result.merged_files?.forEach((file) => told.add(file));
      if (!(await confirmed(result, request.force))) return null;
      request = {
        ...request,
        force: true,
        operation_id: newID(),
        ...(result.dependents_digest ? { dependents_digest: result.dependents_digest } : {}),
      };
      result = await exclusive(() => settle(request));
    }
    reportUnseenFiles(result);
    return result;
  };
}
