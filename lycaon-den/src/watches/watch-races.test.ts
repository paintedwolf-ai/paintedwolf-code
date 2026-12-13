// @vitest-environment jsdom
import { beforeEach, expect, it, vi } from "vitest";
import type { AgentWatch, ProjectWatchListResponse, StandingWatch, WatchRun } from "../api/types.ts";
import { stubClient } from "../test/client-fixture.ts";
import {
  applyWatchRunUpdatedEvent, projectWatchesFor, refreshProjectWatches, refreshSessionWatches,
  removeStandingWatchFromStore, retainProjectWatchesProject, sessionWatchesFor,
  upsertAgentWatchInStore, upsertStandingWatchInStore,
} from "./watches-store.ts";

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => { resolve = done; });
  return { promise, resolve };
}

const now = new Date().toISOString();
const watch: StandingWatch = {
  watch_id: "standing", project_id: "project", owner_person_id: "owner", name: "Check",
  prompt: "Check", conditions: [{ kind: "timer", every_minutes: 90 }],
  condition_summary: "Every 90 min", min_gap_minutes: 15, target: { kind: "new_chat" },
  workflow_id: "default", model_id: "", run_spend_limit_nano_usd: 2e9, allow_unpriced: false,
  daily_run_cap: 8, time_zone: "UTC", state: "enabled", revision: 1, created_at: now, updated_at: now,
};

function list(...rows: StandingWatch[]): ProjectWatchListResponse {
  return {
    watches: rows.map(standing_watch => ({
      watch_id: standing_watch.watch_id, owner_kind: "person", project_id: "project",
      revision: standing_watch.revision, standing_watch,
    })),
    daily_spend_cap_nano_usd: 0, has_unpriced_standing_watch: false, enabled_standing_total: rows.length,
  };
}

beforeEach(() => retainProjectWatchesProject(null));

it("coalesces intervening creation, deletion and run events without publishing an obsolete list", async () => {
  const stale = deferred<ProjectWatchListResponse>();
  const fresh = deferred<ProjectWatchListResponse>();
  const read = vi.fn().mockReturnValueOnce(stale.promise).mockReturnValueOnce(fresh.promise);
  const client = stubClient({ listProjectWatches: read });
  const deleted = { ...watch, watch_id: "deleted" };
  upsertStandingWatchInStore(deleted);
  const loading = refreshProjectWatches(client, "project");
  removeStandingWatchFromStore("project", deleted.watch_id);
  upsertStandingWatchInStore(watch);
  const run: WatchRun = {
    run_id: "run", watch_id: watch.watch_id, watch_name: watch.name, project_id: "project",
    scheduled_at: now, status: "completed", ended_at: now, created_at: now, missed_count: 0,
    spend_limit_nano_usd: 2e9, allow_unpriced: false, session_id: "session",
  };
  const event = { ...run, revision: 5, run };
  applyWatchRunUpdatedEvent(event, client);
  applyWatchRunUpdatedEvent(event, client);
  upsertStandingWatchInStore({ ...watch, name: "Updated", revision: 6 });
  stale.resolve(list(deleted));
  await stale.promise;
  expect(read).toHaveBeenCalledTimes(2);
  const view = () => projectWatchesFor("project");
  expect(view().standingWatches.map(w => w.name)).toEqual(["Updated"]);
  expect(view().recentlyEndedRuns).toEqual([run]);
  fresh.resolve(list({ ...watch, revision: 6, name: "Updated", recent_runs: [run] }));
  await loading;
  expect(view().loading).toBe(false);
  expect(view().recentlyEndedRuns).toEqual([run]);
  expect(read).toHaveBeenCalledTimes(2);
});

it("keeps terminal session results through an invalidated snapshot and ignores late teardown replies", async () => {
  const source: AgentWatch = {
    watch_id: "agent", session_id: "session", handle: "handle", project_id: "project", owner_kind: "session",
    conditions: watch.conditions, condition_summary: "Timer", delivery: "collect", repeat: true, derived: false,
    keepable: true, state: "live", revision: 1, created_at: now, updated_at: now, expires_at: now,
  };
  const terminal: AgentWatch = { ...source, state: "terminal", revision: 2, terminal_outcome: "canceled" };
  const first = deferred<{ watches: AgentWatch[] }>();
  const read = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValueOnce({ watches: [source] });
  const loading = refreshSessionWatches(stubClient({ listWatches: read }), "session");
  upsertAgentWatchInStore(terminal);
  first.resolve({ watches: [source] });
  await loading;
  expect(read).toHaveBeenCalledTimes(2);
  expect(sessionWatchesFor("session").byHandle.get("handle")).toEqual(terminal);
  const client = stubClient({ listWatches: async () => ({ watches: [source] }), listProjectWatches: async () => list(watch) });
  const reads = [refreshProjectWatches(client, "project"), refreshSessionWatches(client, "session")];
  retainProjectWatchesProject(null);
  await Promise.all(reads);
  expect(projectWatchesFor("project").hydrated).toBe(false);
  expect(sessionWatchesFor("session").hydrated).toBe(false);
});

it("orders explicit reads independently from write invalidation and recovers from errors", async () => {
  const slow = deferred<ProjectWatchListResponse>();
  const listProjectWatches = vi.fn().mockReturnValueOnce(slow.promise)
    .mockResolvedValueOnce(list(watch))
    .mockRejectedValueOnce(new Error("Disconnected"))
    .mockResolvedValueOnce(list({ ...watch, name: "Recovered", revision: 2 }));
  const client = stubClient({ listProjectWatches });
  const view = () => projectWatchesFor("project");
  const superseded = refreshProjectWatches(client, "project");
  await refreshProjectWatches(client, "project");
  slow.resolve(list());
  await superseded;
  expect(view().standingById.get(watch.watch_id)).toEqual(watch);
  await refreshProjectWatches(client, "project");
  expect(view()).toMatchObject({ loading: false, error: "Disconnected" });
  expect(view().standingWatches).toHaveLength(1);
  await refreshProjectWatches(client, "project");
  expect(view().standingById.get(watch.watch_id)?.name).toBe("Recovered");
  expect(view()).toMatchObject({ loading: false, error: null });
});
