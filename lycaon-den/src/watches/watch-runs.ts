import type { StandingWatch, WatchRun } from "../api/types.ts";

export function isEndedRunStatus(status: WatchRun["status"]): boolean {
  return status !== "pending" && status !== "queued" && status !== "running" && status !== "waiting_for_owner";
}

function prefer(previous: WatchRun | undefined, incoming: WatchRun) {
  return previous && isEndedRunStatus(previous.status) && !isEndedRunStatus(incoming.status)
    ? previous : incoming;
}

// Mutation replies and watch events carry configuration, not a complete run window.
export function reconcileRuns(previous: StandingWatch | undefined, incoming: StandingWatch, full: boolean): StandingWatch {
  if (!previous) return incoming;
  const known = new Map(previous.recent_runs?.map(run => [run.run_id, run]));
  const runs = full ? new Map<string, WatchRun>() : new Map(known);
  for (const run of incoming.recent_runs ?? []) runs.set(run.run_id, prefer(known.get(run.run_id), run));
  const active = incoming.active_run ?? (!full ? previous.active_run : undefined);
  const active_run = active && !isEndedRunStatus(runs.get(active.run_id)?.status ?? active.status)
    ? active : undefined;
  if (active_run) runs.delete(active_run.run_id);
  return { ...incoming, active_run, recent_runs: [...runs.values()] };
}

export function applyRun(watch: StandingWatch, run: WatchRun) {
  const active = run.status === "running" || run.status === "waiting_for_owner";
  return reconcileRuns(watch, {
    ...watch, active_run: active ? run : undefined, recent_runs: [run],
  }, false);
}
