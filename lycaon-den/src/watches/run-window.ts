import type { StandingWatch, WatchRun } from "../api/types.ts";
import { WATCH_RUN_WATCH_STATE } from "../api/vocab.generated.ts";

const windowMs = 24 * 3_600_000;
// The order in which the host picks a watch's active run. Run events carry no such choice.
const priorities = new Map([
  ["waiting_for_owner", 4],
  ["running", 3],
  ["queued", 2],
  ["pending", 1],
]);

function priority(run: WatchRun): number {
  return priorities.get(run.status) ?? 0;
}

/** The outstanding run of the highest rank; among equals, the newest. */
function activeRun(newestFirst: readonly WatchRun[]): WatchRun | undefined {
  let active: WatchRun | undefined;
  for (const run of newestFirst) {
    if (priority(run) > (active ? priority(active) : 0)) active = run;
  }
  return active;
}

// UTC timestamps may have different fractional precision.
export function compareRunTime(a: string, b: string): number {
  return Date.parse(a) - Date.parse(b) || a.replace(/Z$/, "").localeCompare(b.replace(/Z$/, ""));
}

export class RunWindow {
  private readonly rows = new Map<string, WatchRun>();
  private timer?: ReturnType<typeof setTimeout>;

  merge(run: WatchRun): void {
    const current = this.rows.get(run.run_id);
    if (!current || current.sequence < run.sequence) this.rows.set(run.run_id, run);
  }

  mergeStanding(watch: StandingWatch): void {
    if (watch.active_run) this.merge(watch.active_run);
    for (const run of watch.recent_runs ?? []) this.merge(run);
  }

  replace(runs: WatchRun[], sequence: number): void {
    const ids = new Set(runs.map((r) => r.run_id));
    for (const [id, run] of this.rows) {
      if (run.sequence <= sequence && !ids.has(id)) this.rows.delete(id);
    }
    for (const run of runs) {
      const current = this.rows.get(run.run_id);
      if (!current || run.sequence >= current.sequence) this.rows.set(run.run_id, run);
    }
  }

  dispose(): void {
    clearTimeout(this.timer);
    this.timer = undefined;
  }

  project(watches: StandingWatch[], deleted: ReadonlySet<string>, publish: () => void) {
    const byId = new Map(watches.map((watch) => [watch.watch_id, watch]));
    const recent = new Map<string, WatchRun[]>();
    const outstandingRuns: WatchRun[] = [];
    const recentlyEndedRuns: WatchRun[] = [];
    const now = Date.now();
    let expiry = Infinity;
    this.dispose();
    for (const [id, row] of this.rows) {
      const state = deleted.has(row.watch_id) ? WATCH_RUN_WATCH_STATE.DELETED : byId.get(row.watch_id)?.state ?? row.watch_state;
      const run = row.watch_state === state ? row : { ...row, watch_state: state };
      if (priority(run)) {
        outstandingRuns.push(run);
      } else {
        const until = Date.parse(run.ended_at ?? "") + windowMs;
        if (!(until > now)) {
          this.rows.delete(id);
          continue;
        }
        expiry = Math.min(expiry, until);
        recentlyEndedRuns.push(run);
      }
      const rows = recent.get(run.watch_id) ?? [];
      rows.push(run);
      recent.set(run.watch_id, rows);
    }
    if (Number.isFinite(expiry)) this.timer = setTimeout(publish, Math.min(expiry - now, windowMs));
    outstandingRuns.sort((a, b) => compareRunTime(a.scheduled_at, b.scheduled_at) || a.run_id.localeCompare(b.run_id));
    recentlyEndedRuns.sort((a, b) => compareRunTime(b.ended_at ?? b.created_at, a.ended_at ?? a.created_at) || b.run_id.localeCompare(a.run_id));
    const standing = watches.map((watch) => {
      const rows = recent.get(watch.watch_id) ?? [];
      rows.sort((a, b) =>
        compareRunTime(b.scheduled_at, a.scheduled_at) ||
        compareRunTime(b.created_at, a.created_at) ||
        b.run_id.localeCompare(a.run_id));
      return { ...watch, active_run: activeRun(rows), recent_runs: rows };
    });
    return { standing, outstandingRuns, recentlyEndedRuns };
  }
}
