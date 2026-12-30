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
  /** Runs one attempt apart from other changes of the project's folders. */
  exclusive?: <T>(attempt: () => Promise<T>) => Promise<T>;
}) {
  // Removals whose outcome could not be read. The next attempt looks for it and
  // never sends the request again: what it would end may have changed since.
  const pending = new Map<string, ProjectRemovalRequest>();
  const newID = options.operationId ?? (() => crypto.randomUUID());
  const pause = options.pause ?? statusPause;
  const exclusive = options.exclusive ?? (<T>(attempt: () => Promise<T>) => attempt());

  return async (client: RemovalClient, subject: RemovalSubject): Promise<SettledRemoval | null> => {
    const { projectId, target } = subject;
    const key = target.kind === "folder" ? `${projectId}/${target.rootId}` : projectId;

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

    const follow = async (request: ProjectRemovalRequest, accepted: ProjectRemovalResult) => {
      let result = accepted;
      let lastProgress = "";
      // The host answers with the removal that already runs for the same subject.
      const operationId = accepted.operation_id;
      if (result.progress) pending.set(key, { ...request, operation_id: operationId });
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

    const settle = async (request: ProjectRemovalRequest) => follow(request, await accept(request));

    /**
     * The outcome of an earlier removal. Null when the host never got the request,
     * or when work kept the subject then: what is in use now has to be asked anew.
     */
    const earlier = async (request: ProjectRemovalRequest) => {
      try {
        const result = await follow(request, await readStatus(request.operation_id));
        return result.failure_code === API_ERROR_CODE.ROOT_BUSY ? null : result;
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

    const told = new Set<string>();
    const open = pending.get(key);
    const found = open ? await exclusive(() => earlier(open)) : null;
    let request: ProjectRemovalRequest;
    let result: ProjectRemovalResult;
    if (open && found) {
      [request, result] = [open, found];
    } else {
      const root = target.kind === "folder" ? { root_id: target.rootId } : {};
      request = { ...(await subject.begin()), operation_id: newID(), ...root };
      result = await exclusive(() => settle(request));
    }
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
    return { result, told };
  };
}
