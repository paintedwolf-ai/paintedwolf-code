import { createEffect, createSignal, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";

/** Workspace selector the host names for the paths one worker job wrote. */
export type WorkerJobWorkspace = { workspaceKey: string; expectedIncarnation?: string };

/**
 * Asks the host which worker workspace holds a job's writes. A job the host
 * gives no workspace (shared scope, review, or one it cannot name now) has
 * none, so its links refuse exactly as their reads would.
 */
export async function loadWorkerJobWorkspace(
  client: Pick<LycaonClient, "getWorkerJobWorkspace">,
  sessionId: string,
  jobId: string,
  signal?: AbortSignal,
): Promise<WorkerJobWorkspace | undefined> {
  try {
    const descriptor = await client.getWorkerJobWorkspace(sessionId, jobId, signal);
    return {
      workspaceKey: descriptor.workspace_key,
      ...(descriptor.incarnation ? { expectedIncarnation: descriptor.incarnation } : {}),
    };
  } catch {
    return undefined;
  }
}

/** Tracks the host's workspace for `jobId`, asked through a session of its family. */
export function createWorkerJobWorkspace(
  client: () => Pick<LycaonClient, "getWorkerJobWorkspace"> | null,
  familySessionId: Accessor<string>,
  jobId: string,
): Accessor<WorkerJobWorkspace | undefined> {
  const [workspace, setWorkspace] = createSignal<WorkerJobWorkspace>();
  createEffect(() => ({ sessionId: familySessionId(), host: client() }), ({ sessionId, host }) => {
    setWorkspace(undefined);
    if (!sessionId || !host) return;
    const aborter = new AbortController();
    void loadWorkerJobWorkspace(host, sessionId, jobId, aborter.signal).then((found) => {
      if (!aborter.signal.aborted) setWorkspace(found);
    });
    return () => aborter.abort();
  });
  return workspace;
}
