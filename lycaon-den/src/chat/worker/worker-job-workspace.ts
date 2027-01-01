import { createEffect, createSignal, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";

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

/** Tracks the host's workspace for `jobId`, asked through a session of its family. */
export function createWorkerJobWorkspace(
  client: () => Pick<LycaonClient, "getWorkerJobWorkspace"> | null,
  familySessionId: Accessor<string>,
  jobId: string | Accessor<string>,
): Accessor<WorkerJobWorkspace | undefined> {
  const [workspace, setWorkspace] = createSignal<WorkerJobWorkspace>();
  createEffect(
    () => ({
      sessionId: familySessionId(),
      currentJobId: typeof jobId === "function" ? jobId() : jobId,
      host: client(),
    }),
    ({ sessionId, currentJobId, host }) => {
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
    },
  );
  return workspace;
}
