import type { LycaonClient } from "../../api/client.ts";
import type { ProjectBackgroundProcess } from "../../api/types.ts";
import type { RunningCommandSummary } from "../../session/confirm-chat-delete.ts";

/**
 * Result of checking whether background commands are currently running.
 * Callers must distinguish a confirmed empty list from a failed check.
 */
export type RunningCommandsCheck<T extends RunningCommandSummary = RunningCommandSummary> =
  | { status: "known"; processes: readonly T[] }
  | { status: "unknown"; processes: readonly T[]; cause: unknown };

export type ProjectRunningCommandsClient = Partial<
  Pick<LycaonClient, "listProjectBackgroundProcesses">
>;

/**
 * Queries running background commands for a project without collapsing read
 * failures into an empty list.
 */
export async function checkProjectRunningCommands(
  client: ProjectRunningCommandsClient | null | undefined,
  projectId: string,
): Promise<RunningCommandsCheck<ProjectBackgroundProcess>> {
  if (!client || typeof client.listProjectBackgroundProcesses !== "function") {
    return { status: "known", processes: [] };
  }
  try {
    const resp = await client.listProjectBackgroundProcesses(projectId);
    const running: ProjectBackgroundProcess[] = (resp.processes ?? []).filter((p) => p.running);
    return { status: "known", processes: running };
  } catch (cause) {
    return { status: "unknown", processes: [], cause };
  }
}
