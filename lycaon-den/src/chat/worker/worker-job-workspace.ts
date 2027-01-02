import { createEffect, createMemo, createSignal, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { WorkerTask } from "../../api/types.ts";
import { API_ERROR_CODE, WORKER_STATUS, WORKER_WORKSPACE_KIND } from "../../api/vocab.generated.ts";
import { isWorkerStatusTerminal } from "../../api/vocab-groups.generated.ts";

/** Workspace selector the host names for the paths one worker job wrote. */
export type WorkerJobWorkspace = { workspaceKey: string; expectedIncarnation?: string };

/** How long a workspace the host cannot name yet waits before it is asked for again. */
const FIRST_REREAD_MS = 1_000;
const LONGEST_REREAD_MS = 60_000;

/**
 * Asks the host which worker workspace holds a job's writes. "absent" is a job
 * without one, "unread" a host that cannot tell right now. Links without a
 * workspace refuse exactly as their reads would.
 */
async function loadWorkerJobWorkspace(
  client: Pick<LycaonClient, "getWorkerJobWorkspace">,
  sessionId: string,
  jobId: string,
  signal?: AbortSignal,
): Promise<WorkerJobWorkspace | "absent" | "unread" | undefined> {
  try {
    const descriptor = await client.getWorkerJobWorkspace(sessionId, jobId, signal);
    return {
      workspaceKey: descriptor.workspace_key,
      ...(descriptor.incarnation ? { expectedIncarnation: descriptor.incarnation } : {}),
    };
  } catch (error) {
    const code = error instanceof LycaonApiError ? error.code : undefined;
    if (code === API_ERROR_CODE.WORKER_WORKSPACE_NOT_FOUND) return "absent";
    return code === API_ERROR_CODE.SOURCE_UNAVAILABLE ? "unread" : undefined;
  }
}

type WorkerJob = Pick<WorkerTask, "id" | "status" | "workspace_kind">;

/**
 * Tracks the host's workspace for `job`, asked through a session of its family.
 * Only a started job that works in a folder of its own is asked about. The folder
 * is made after the job starts, so an absent one is asked for until the job ends.
 */
export function createWorkerJobWorkspace(
  client: () => Pick<LycaonClient, "getWorkerJobWorkspace"> | null,
  familySessionId: Accessor<string>,
  job: Accessor<WorkerJob>,
): Accessor<WorkerJobWorkspace | undefined> {
  const [workspace, setWorkspace] = createSignal<WorkerJobWorkspace>();
  const wanted = createMemo(() => {
    const { id, status, workspace_kind: kind } = job();
    const hasFolder = kind === WORKER_WORKSPACE_KIND.OWN_FOLDER && status !== WORKER_STATUS.PENDING;
    return { sessionId: familySessionId(), jobId: hasFolder ? id : "", status, host: client() };
  }, {
    equals: (a, b) => a.sessionId === b.sessionId && a.jobId === b.jobId && a.status === b.status && a.host === b.host,
  });
  let shown = "";
  createEffect(wanted, ({ sessionId, jobId, status, host }) => {
    // A new status of the same job keeps its links working while the host is asked.
    const subject = `${sessionId}/${jobId}`;
    if (subject !== shown || !host) setWorkspace(undefined);
    shown = subject;
    if (!sessionId || !jobId || !host) return;
    const aborter = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    const ask = (wait: number) => {
      void loadWorkerJobWorkspace(host, sessionId, jobId, aborter.signal).then((found) => {
        if (aborter.signal.aborted) return;
        if (found !== "unread") setWorkspace(found === "absent" ? undefined : found);
        if (found === "unread" || (found === "absent" && !isWorkerStatusTerminal(status))) {
          timer = setTimeout(() => ask(Math.min(wait * 2, LONGEST_REREAD_MS)), wait);
        }
      });
    };
    ask(FIRST_REREAD_MS);
    return () => { aborter.abort(); clearTimeout(timer); };
  });
  return workspace;
}
