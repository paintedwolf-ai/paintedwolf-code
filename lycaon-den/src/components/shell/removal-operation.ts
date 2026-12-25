import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { ProjectRemovalProgress, ProjectRemovalRequest, ProjectRemovalResult } from "../../api/types.ts";
import { isApiErrorCodeProjectRemovalUnconfirmed } from "../../api/vocab-groups.generated.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { clientNoticeError } from "../../notices/client-notices.ts";
import type { ClientNoticeKind } from "../../notices/client-notices.generated.ts";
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
  rootId?: string;
  /** Builds the first request; a retry of an unconfirmed removal skips it. */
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

export type SettledRemoval = {
  result: ProjectRemovalResult;
  /** Files of interrupted merges that a question already named. */
  told: ReadonlySet<string>;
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

/**
 * Accepts a removal, reads it until it settles, and asks the person again while
 * work keeps the subject. Resolves to null when the person keeps it.
 */
export function createRemovalOperation(options: RemovalTiming & {
  confirm: ConfirmDestructivePresenter;
  /** Runs one attempt apart from other changes of the project's folders. */
  exclusive?: (attempt: () => Promise<ProjectRemovalResult>) => Promise<ProjectRemovalResult>;
}) {
  // An uncertain transport result keeps its identity for an exact retry.
  const pending = new Map<string, ProjectRemovalRequest>();
  const newID = options.operationId ?? (() => crypto.randomUUID());
  const pause = options.pause ?? statusPause;
  const exclusive = options.exclusive ?? ((attempt) => attempt());

  return async (client: RemovalClient, subject: RemovalSubject): Promise<SettledRemoval | null> => {
    const { projectId, rootId } = subject;
    const key = rootId ? `${projectId}/${rootId}` : projectId;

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

    const accept = async (request: ProjectRemovalRequest) => {
      pending.set(key, request);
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

    const settle = async (request: ProjectRemovalRequest) => {
      let result = await accept(request);
      let lastProgress = "";
      while (result.progress) {
        const current = JSON.stringify(result.progress);
        if (current !== lastProgress) subject.progress?.(result.progress);
        lastProgress = current;
        await pause(0);
        result = await readStatus(request.operation_id);
      }
      pending.delete(key);
      return result;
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

    const told = new Set<string>();
    let request: ProjectRemovalRequest = pending.get(key) ??
      { ...(await subject.begin()), operation_id: newID(), ...(rootId ? { root_id: rootId } : {}) };
    let result = await exclusive(() => settle(request));
    while (result.failure_code === API_ERROR_CODE.ROOT_BUSY) {
      result.merged_files?.forEach((file) => told.add(file));
      if (!(await confirmed(result, request.force))) return null;
      request = { ...request, force: true, operation_id: newID() };
      result = await exclusive(() => settle(request));
    }
    return { result, told };
  };
}
