import type { StandingWatch, WatchRun } from "../api/types.ts";

export function isEndedRunStatus(status: WatchRun["status"]): boolean {
  return status !== "pending" && status !== "queued" && status !== "running" && status !== "waiting_for_owner";
}

function prefer(previous: WatchRun | undefined, incoming: WatchRun) {
  return previous && isEndedRunStatus(previous.status) && !isEndedRunStatus(incoming.status)
    ? previous : incoming;
}

// Mutation replies and events can carry only one run, or configuration alone.
// Only an authoritative list replaces the whole run window.
export function reconcileRuns(previous: StandingWatch | undefined, incoming: StandingWatch, full: boolean): StandingWatch {
  const known = new Map(previous?.recent_runs?.map(run => [run.run_id, run]));
  const runs = full ? new Map<string, WatchRun>() : new Map(known);
  for (const run of incoming.recent_runs ?? []) {
    runs.set(run.run_id, prefer(known.get(run.run_id), run));
  }
  let active = incoming.active_run;
  if (active) {
    const accepted = prefer(known.get(active.run_id), active);
    if (accepted !== active) {
      runs.set(accepted.run_id, accepted);
      active = undefined;
    }
  }
  if (!active && !full && previous?.active_run && !runs.has(previous.active_run.run_id)) {
    active = previous.active_run;
  }
  if (active) runs.delete(active.run_id);
  if (!runs.size && !incoming.recent_runs && active === incoming.active_run) return incoming;
  return { ...incoming, active_run: active, recent_runs: [...runs.values()] };
}

export function applyRun(watch: StandingWatch, run: WatchRun) {
  const active = run.status === "running" || run.status === "waiting_for_owner";
  return reconcileRuns(watch, {
    ...watch, active_run: active ? run : undefined, recent_runs: [run],
  }, false);
}
