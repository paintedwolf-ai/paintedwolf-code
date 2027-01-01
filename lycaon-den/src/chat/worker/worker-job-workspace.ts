import { createEffect, createMemo, createSignal, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { WorkerTask } from "../../api/types.ts";
import { API_ERROR_CODE, WORKER_WORKSPACE_KIND } from "../../api/vocab.generated.ts";

/** Workspace selector the host names for the paths one worker job wrote. */
export type WorkerJobWorkspace = { workspaceKey: string; expectedIncarnation?: string };

/** How long a workspace the host cannot read right now waits before it is asked for again. */
const FIRST_REREAD_MS = 1_000;
const LONGEST_REREAD_MS = 60_000;

/**
 * Asks the host which worker workspace holds a job's writes. A job the host
 * gives no workspace (shared scope, or review) has none, so its links refuse
 * exactly as their reads would. "unread" means the host cannot tell right now.
 */
async function loadWorkerJobWorkspace(
  client: Pick<LycaonClient, "getWorkerJobWorkspace">,
  sessionId: string,
  jobId: string,
  signal?: AbortSignal,
): Promise<WorkerJobWorkspace | "unread" | undefined> {
  try {
    const descriptor = await client.getWorkerJobWorkspace(sessionId, jobId, signal);
    return {
      workspaceKey: descriptor.workspace_key,
      ...(descriptor.incarnation ? { expectedIncarnation: descriptor.incarnation } : {}),
    };
  } catch (error) {
    return error instanceof LycaonApiError && error.code === API_ERROR_CODE.SOURCE_UNAVAILABLE ? "unread" : undefined;
  }
}

type WorkerJob = Pick<WorkerTask, "id" | "workspace_kind">;

/**
 * Tracks the host's workspace for `job`, asked through a session of its family.
 * The job itself says whether it has a folder of its own; any other job is never
 * asked about, and news about the same job asks nothing again.
 */
export function createWorkerJobWorkspace(
  client: () => Pick<LycaonClient, "getWorkerJobWorkspace"> | null,
  familySessionId: Accessor<string>,
  job: Accessor<WorkerJob>,
): Accessor<WorkerJobWorkspace | undefined> {
  const [workspace, setWorkspace] = createSignal<WorkerJobWorkspace>();
  const wanted = createMemo(() => ({
    sessionId: familySessionId(),
    currentJobId: job().workspace_kind === WORKER_WORKSPACE_KIND.OWN_FOLDER ? job().id : "",
    host: client(),
  }),
    { equals: (a, b) => a.sessionId === b.sessionId && a.currentJobId === b.currentJobId && a.host === b.host });
  createEffect(wanted, ({ sessionId, currentJobId, host }) => {
    setWorkspace(undefined);
    if (!sessionId || !currentJobId || !host) return;
    const aborter = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    const ask = (wait: number) => {
      void loadWorkerJobWorkspace(host, sessionId, currentJobId, aborter.signal).then((found) => {
        if (aborter.signal.aborted) return;
        if (found === "unread") timer = setTimeout(() => ask(Math.min(wait * 2, LONGEST_REREAD_MS)), wait);
        else setWorkspace(found);
      });
    };
    ask(FIRST_REREAD_MS);
    return () => { aborter.abort(); clearTimeout(timer); };
  });
  return workspace;
}
