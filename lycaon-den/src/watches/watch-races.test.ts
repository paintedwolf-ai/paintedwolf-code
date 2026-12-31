// @vitest-environment jsdom
import { beforeEach, expect, it, vi } from "vitest";
import type { AgentWatch, ProjectWatchSnapshot, StandingWatch, WatchRun } from "../api/types.ts";
import { LycaonApiError } from "../api/http.ts";
import { lookupStandingWatch } from "./watch-lookup.ts";
import { stubClient } from "../test/client-fixture.ts";
import {
  deleteProjectStandingWatchAction,
  pauseProjectStandingWatchAction,
  resumeProjectStandingWatchAction,
  updateProjectStandingWatchAction,
} from "./watches-actions.ts";
import {
  allPublishedProjectWatches,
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

function list(...rows: StandingWatch[]): ProjectWatchSnapshot {
  return {
    sequence: 0, runs: [], watches: rows.map(standing_watch => ({
      watch_id: standing_watch.watch_id, owner_kind: "person", project_id: "project",
      revision: standing_watch.revision, standing_watch,
    })),
    daily_spend_cap_nano_usd: 0, has_unpriced_standing_watch: false, enabled_standing_total: rows.length,
  };
}

beforeEach(() => retainProjectWatchesProject(null));

it("coalesces intervening creation, deletion and run events without publishing an obsolete list", async () => {
  const stale = deferred<ProjectWatchSnapshot>();
  const fresh = deferred<ProjectWatchSnapshot>();
  const read = vi.fn().mockReturnValueOnce(stale.promise).mockReturnValueOnce(fresh.promise);
  const client = stubClient({ getProjectWatchSnapshot: read });
  const deleted = { ...watch, watch_id: "deleted" };
  upsertStandingWatchInStore(deleted);
  const loading = refreshProjectWatches(client, "project");
  removeStandingWatchFromStore("project", deleted.watch_id);
  upsertStandingWatchInStore(watch);
  const run: WatchRun = {
    sequence: 5, watch_state: "enabled", run_id: "run", watch_id: watch.watch_id, watch_name: watch.name, project_id: "project",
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
  const client = stubClient({ listWatches: async () => ({ watches: [source] }), getProjectWatchSnapshot: async () => list(watch) });
  const reads = [refreshProjectWatches(client, "project"), refreshSessionWatches(client, "session")];
  retainProjectWatchesProject(null);
  await Promise.all(reads);
  expect(projectWatchesFor("project").hydrated).toBe(false);
  expect(sessionWatchesFor("session").hydrated).toBe(false);
});

it("orders explicit reads independently from write invalidation and recovers from errors", async () => {
  const slow = deferred<ProjectWatchSnapshot>();
  const getProjectWatchSnapshot = vi.fn().mockReturnValueOnce(slow.promise)
    .mockResolvedValueOnce(list(watch))
    .mockRejectedValueOnce(new Error("Disconnected"))
    .mockResolvedValueOnce(list({ ...watch, name: "Recovered", revision: 2 }));
  const client = stubClient({ getProjectWatchSnapshot });
  const view = () => projectWatchesFor("project");
  const superseded = refreshProjectWatches(client, "project");
  await refreshProjectWatches(client, "project");
  slow.resolve(list());
  await superseded;
  expect(view().standingById.get(watch.watch_id)).toMatchObject(watch);
  await refreshProjectWatches(client, "project");
  expect(view()).toMatchObject({ loading: false, error: "Disconnected" });
  expect(view().standingWatches).toHaveLength(1);
  await refreshProjectWatches(client, "project");
  expect(view().standingById.get(watch.watch_id)?.name).toBe("Recovered");
  expect(view()).toMatchObject({ loading: false, error: null });
});

it("distinguishes requeue of the active run from a separate queued run and retains terminal evidence", () => {
  upsertStandingWatchInStore(watch);
  let sequence = 0;
  const publish = (run_id: string, status: WatchRun["status"], version = ++sequence) => {
    const run: WatchRun = {
      sequence: version, watch_state: "enabled", run_id, status, watch_id: watch.watch_id, watch_name: watch.name, project_id: "project",
      scheduled_at: now, created_at: now, missed_count: 0, session_id: "chat",
      spend_limit_nano_usd: 2e9, allow_unpriced: false,
      ...(status === "completed" ? { ended_at: now } : {}),
    };
    applyWatchRunUpdatedEvent({ ...run, revision: version, run });
  };
  const view = () => projectWatchesFor("project");
  publish("active", "running");
  publish("other", "queued");
  expect(view().outstandingRuns.find(run => run.status === "running")?.run_id).toBe("active");
  publish("active", "queued");
  expect(view().outstandingRuns.filter(run => run.status === "running").length).toBe(0);
  expect(view().outstandingRuns.filter(run => run.status === "queued").map(run => run.run_id)).toEqual(["active", "other"]);
  publish("active", "running");
  publish("active", "completed");
  publish("active", "running", 4);
  expect(view().outstandingRuns.filter(run => run.status === "running").length).toBe(0);
  expect(view().recentlyEndedRuns.map(run => run.run_id)).toEqual(["active"]);
  expect(view().outstandingRuns.filter(run => run.status === "queued").map(run => run.run_id)).toEqual(["other"]);
  expect(view().standingById.get(watch.watch_id)?.revision).toBe(watch.revision);
});

it("hydrates unaffected watches during continuous events without an unbounded read loop", async () => {
  const other = { ...watch, watch_id: "other" };
  const getProjectWatchSnapshot = vi.fn(async () => {
    upsertStandingWatchInStore({ ...watch, revision: ++revision });
    return list(other, watch);
  });
  let revision = 1;
  await refreshProjectWatches(stubClient({ getProjectWatchSnapshot }), "project");
  const result = projectWatchesFor("project");
  expect(getProjectWatchSnapshot).toHaveBeenCalledTimes(2);
  expect(result).toMatchObject({ hydrated: true, loading: false });
  expect(result.standingById.get("other")?.revision).toBe(1);
  expect(result.standingById.get(watch.watch_id)?.revision).toBe(3);
});

it("validates both identities on a direct lookup and keeps unrelated errors retryable", async () => {
  const completed: StandingWatch = { ...watch, state: "completed" };
  const projectMissing = new LycaonApiError("Unavailable", 404, "project_not_found");
  const item = {
    project_id: watch.project_id, watch_id: watch.watch_id, owner_kind: "person",
    revision: completed.revision, standing_watch: completed,
  };
  const read = vi.fn().mockRejectedValueOnce(projectMissing)
    .mockRejectedValueOnce(new LycaonApiError("Unavailable", 404, "watch_not_found"));
  const client = stubClient({ getProjectWatch: read });
  const lookup = () => lookupStandingWatch(client, watch.project_id, watch.watch_id);
  await expect(lookup()).rejects.toBe(projectMissing);
  await expect(lookup()).resolves.toBeUndefined();
  for (const invalid of [
    { ...item, project_id: "other-project" },
    { ...item, standing_watch: { ...completed, watch_id: "other-watch" } },
    { ...item, owner_kind: "session" },
    { ...item, standing_watch: { ...completed, revision: 0 } },
  ]) {
    read.mockResolvedValueOnce(invalid);
    await expect(lookup()).resolves.toBeUndefined();
  }
  read.mockResolvedValueOnce(item);
  await expect(lookup()).resolves.toEqual(completed);
});

it("keeps the higher revision when a watch changes during snapshot reload", async () => {
  // Case 1: local rev 2 changed during the applied reload, snapshot arrives with newer rev 3 -> takes snapshot rev 3.
  const first = deferred<ProjectWatchSnapshot>();
  const second = deferred<ProjectWatchSnapshot>();
  const getProjectWatchSnapshot = vi.fn()
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const client = stubClient({ getProjectWatchSnapshot });

  const loading1 = refreshProjectWatches(client, "project");
  upsertStandingWatchInStore({ ...watch, name: "Initial rev 1", revision: 1 });
  first.resolve(list({ ...watch, name: "Stale rev 1", revision: 1 }));
  await first.promise;
  // Wait for the coalesced second snapshot request to start, then mutate locally during it.
  await Promise.resolve();
  expect(getProjectWatchSnapshot).toHaveBeenCalledTimes(2);
  upsertStandingWatchInStore({ ...watch, name: "Local rev 2", revision: 2 });
  second.resolve(list({ ...watch, name: "Snapshot rev 3", revision: 3 }));
  await loading1;
  expect(projectWatchesFor("project").standingById.get(watch.watch_id)).toMatchObject({
    revision: 3,
    name: "Snapshot rev 3",
  });

  // Case 2: local rev 3 changed during the applied reload, snapshot arrives with older rev 2 -> keeps local rev 3.
  retainProjectWatchesProject(null);
  const third = deferred<ProjectWatchSnapshot>();
  const fourth = deferred<ProjectWatchSnapshot>();
  getProjectWatchSnapshot
    .mockReturnValueOnce(third.promise)
    .mockReturnValueOnce(fourth.promise);

  const loading2 = refreshProjectWatches(client, "project");
  upsertStandingWatchInStore({ ...watch, name: "Initial rev 1", revision: 1 });
  third.resolve(list({ ...watch, name: "Stale rev 1", revision: 1 }));
  await third.promise;
  await Promise.resolve();
  expect(getProjectWatchSnapshot).toHaveBeenCalledTimes(4);
  upsertStandingWatchInStore({ ...watch, name: "Local rev 3", revision: 3 });
  fourth.resolve(list({ ...watch, name: "Snapshot rev 2", revision: 2 }));
  await loading2;
  expect(projectWatchesFor("project").standingById.get(watch.watch_id)).toMatchObject({
    revision: 3,
    name: "Local rev 3",
  });
});

it("ignores late pause and resume responses after switching away from a dropped project", async () => {
  upsertStandingWatchInStore(watch);
  const pauseReply = deferred<StandingWatch>();
  const resumeReply = deferred<StandingWatch>();
  const client = stubClient({
    pauseStandingWatch: vi.fn().mockReturnValue(pauseReply.promise),
    resumeStandingWatch: vi.fn().mockReturnValue(resumeReply.promise),
  });

  const pausing = pauseProjectStandingWatchAction(client, "project", watch.watch_id, 1);
  const resuming = resumeProjectStandingWatchAction(client, "project", watch.watch_id, 2);

  // Switch to another project, dropping "project" from the watches store.
  retainProjectWatchesProject("other-project");
  expect(allPublishedProjectWatches().has("project")).toBe(false);

  pauseReply.resolve({ ...watch, state: "paused", revision: 2 });
  resumeReply.resolve({ ...watch, state: "enabled", revision: 3 });
  await Promise.all([pausing, resuming]);

  expect(allPublishedProjectWatches().has("project")).toBe(false);
  expect(projectWatchesFor("project").standingWatches).toEqual([]);
});

function agentList(...rows: AgentWatch[]): ProjectWatchSnapshot {
  return {
    sequence: 0,
    runs: [],
    watches: rows.map((agent_watch) => ({
      watch_id: agent_watch.watch_id,
      owner_kind: "session",
      project_id: agent_watch.project_id,
      session_id: agent_watch.session_id,
      revision: agent_watch.revision,
      agent_watch,
    })),
    daily_spend_cap_nano_usd: 0,
    has_unpriced_standing_watch: false,
    enabled_standing_total: 0,
  };
}

const agentWatchBase: AgentWatch = {
  watch_id: "agent-reload",
  session_id: "session-reload",
  handle: "handle-reload",
  project_id: "project",
  owner_kind: "session",
  conditions: watch.conditions,
  condition_summary: "Initial",
  delivery: "collect",
  repeat: true,
  derived: false,
  keepable: true,
  state: "live",
  revision: 1,
  created_at: now,
  updated_at: now,
  expires_at: now,
};

it("takes newer snapshot revision 3 when a live agent watch changes locally to revision 2 during reload", async () => {
  const first = deferred<ProjectWatchSnapshot>();
  const second = deferred<ProjectWatchSnapshot>();
  const getProjectWatchSnapshot = vi.fn()
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const client = stubClient({ getProjectWatchSnapshot });

  const loading = refreshProjectWatches(client, "project");
  upsertAgentWatchInStore({ ...agentWatchBase, condition_summary: "Initial rev 1", revision: 1 });
  first.resolve(agentList({ ...agentWatchBase, condition_summary: "Stale rev 1", revision: 1 }));
  await first.promise;
  await Promise.resolve();
  expect(getProjectWatchSnapshot).toHaveBeenCalledTimes(2);

  upsertAgentWatchInStore({ ...agentWatchBase, condition_summary: "Local rev 2", revision: 2 });
  second.resolve(agentList({ ...agentWatchBase, condition_summary: "Snapshot rev 3", revision: 3 }));
  await loading;

  expect(projectWatchesFor("project").liveAgentWatches).toEqual([
    expect.objectContaining({ revision: 3, condition_summary: "Snapshot rev 3" }),
  ]);
});

it("keeps local revision 3 when a live agent watch changes during reload and snapshot carries older revision 2", async () => {
  const first = deferred<ProjectWatchSnapshot>();
  const second = deferred<ProjectWatchSnapshot>();
  const getProjectWatchSnapshot = vi.fn()
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const client = stubClient({ getProjectWatchSnapshot });

  const loading = refreshProjectWatches(client, "project");
  upsertAgentWatchInStore({ ...agentWatchBase, condition_summary: "Initial rev 1", revision: 1 });
  first.resolve(agentList({ ...agentWatchBase, condition_summary: "Stale rev 1", revision: 1 }));
  await first.promise;
  await Promise.resolve();
  expect(getProjectWatchSnapshot).toHaveBeenCalledTimes(2);

  upsertAgentWatchInStore({ ...agentWatchBase, condition_summary: "Local rev 3", revision: 3 });
  second.resolve(agentList({ ...agentWatchBase, condition_summary: "Snapshot rev 2", revision: 2 }));
  await loading;

  expect(projectWatchesFor("project").liveAgentWatches).toEqual([
    expect.objectContaining({ revision: 3, condition_summary: "Local rev 3" }),
  ]);
});

it("keeps an agent watch ended locally at revision 3 even when the reload snapshot still shows it live at revision 2", async () => {
  const first = deferred<ProjectWatchSnapshot>();
  const second = deferred<ProjectWatchSnapshot>();
  const getProjectWatchSnapshot = vi.fn()
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const client = stubClient({ getProjectWatchSnapshot });

  const loading = refreshProjectWatches(client, "project");
  upsertAgentWatchInStore({ ...agentWatchBase, condition_summary: "Initial rev 1", revision: 1 });
  first.resolve(agentList({ ...agentWatchBase, condition_summary: "Stale rev 1", revision: 1 }));
  await first.promise;
  await Promise.resolve();
  expect(getProjectWatchSnapshot).toHaveBeenCalledTimes(2);

  upsertAgentWatchInStore({
    ...agentWatchBase,
    state: "terminal",
    terminal_outcome: "canceled",
    revision: 3,
  });
  second.resolve(agentList({ ...agentWatchBase, state: "live", condition_summary: "Snapshot live rev 2", revision: 2 }));
  await loading;

  expect(projectWatchesFor("project").liveAgentWatches).toEqual([]);
  expect(sessionWatchesFor("session-reload").byHandle.get("handle-reload")).toMatchObject({
    state: "terminal",
    revision: 3,
    terminal_outcome: "canceled",
  });
});

it.each(["own", "event"] as const)(
  "does not show a removed watch again when an earlier update answers after the project was reopened (%s removal)",
  async (removal) => {
    const pendingUpdate = deferred<StandingWatch>();
    const client = stubClient({
      updateStandingWatch: vi.fn(() => pendingUpdate.promise),
      deleteStandingWatch: vi.fn(async () => undefined),
    });
    upsertStandingWatchInStore(watch);
    const updating = updateProjectStandingWatchAction(client, watch.project_id, watch.watch_id, {
      revision: watch.revision,
      name: "Renamed before delete",
    });
    if (removal === "own") {
      await deleteProjectStandingWatchAction(client, watch.project_id, watch.watch_id, watch.revision);
    } else {
      removeStandingWatchFromStore(watch.project_id, watch.watch_id);
    }
    retainProjectWatchesProject(null);

    pendingUpdate.resolve({ ...watch, name: "Renamed before delete", revision: watch.revision + 1 });
    await updating;
    expect(projectWatchesFor("project").standingById.has(watch.watch_id)).toBe(false);
  },
);

it("keeps an update that answers after a removal was refused", async () => {
  const pendingUpdate = deferred<StandingWatch>();
  const client = stubClient({
    updateStandingWatch: vi.fn(() => pendingUpdate.promise),
    deleteStandingWatch: vi.fn(async () => { throw new Error("refused"); }),
  });
  upsertStandingWatchInStore(watch);
  const updating = updateProjectStandingWatchAction(client, watch.project_id, watch.watch_id, {
    revision: watch.revision,
    name: "Renamed",
  });
  await expect(
    deleteProjectStandingWatchAction(client, watch.project_id, watch.watch_id, watch.revision),
  ).rejects.toThrow("refused");
  pendingUpdate.resolve({ ...watch, name: "Renamed", revision: watch.revision + 1 });
  await updating;
  expect(projectWatchesFor("project").standingById.get(watch.watch_id)?.name).toBe("Renamed");
});
