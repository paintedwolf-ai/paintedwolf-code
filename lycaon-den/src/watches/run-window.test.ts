// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { WATCH_RUN_STATUS_GROUPS, isWatchRunStatusUnsettled } from "../api/vocab-groups.generated.ts";
import { createLycaonClient } from "../api/client-impl.ts";
import type { ProjectWatchSnapshot, StandingWatch, WatchRun } from "../api/types.ts";
import { RunWindow } from "./run-window.ts";
import {
  applyWatchRunUpdatedEvent, applyWatchUpdatedEvent, invalidateWatchesForReconnect,
  projectWatchesFor, refreshProjectWatches, retainProjectWatchesProject,
} from "./watches-store.ts";

const pid = "00000000-0000-4000-8000-000000000101";
const wid = "00000000-0000-4000-8000-000000000102";
const sid = "00000000-0000-4000-8000-000000000103";
const start = "2026-12-01T12:00:00Z";
const watch: StandingWatch = {
  watch_id: wid, project_id: pid, revision: 1, owner_person_id: sid,
  name: "Review", prompt: "Review the build.", conditions: [{ kind: "timer", every_minutes: 15 }],
  condition_summary: "Every 15 minutes", min_gap_minutes: 15,
  target: { kind: "new_chat" }, workflow_id: "default", model_id: "mock:fast",
  run_spend_limit_nano_usd: 2000000000, allow_unpriced: false, daily_run_cap: 8,
  time_zone: "UTC", state: "enabled", created_at: start, updated_at: start,
};

function row(sequence: number, status: WatchRun["status"], values: Partial<WatchRun> = {}): WatchRun {
  return {
    sequence, status, project_id: pid, watch_id: wid, watch_name: watch.name, watch_state: "enabled",
    run_id: "00000000-0000-4000-8000-000000000104", scheduled_at: start,
    created_at: start, missed_count: 2, spend_limit_nano_usd: 2000000000, allow_unpriced: false, ...values,
  };
}

function response(sequence: number, runs: WatchRun[], parent?: StandingWatch) {
  const data: ProjectWatchSnapshot = {
    sequence, runs, watches: parent ? [{
      project_id: pid, watch_id: wid, owner_kind: "person", revision: parent.revision, standing_watch: parent,
    }] : [],
    has_unpriced_standing_watch: false, daily_spend_cap_nano_usd: 0, enabled_standing_total: parent ? 1 : 0,
  };
  return new Response(JSON.stringify(data), { headers: { "Content-Type": "application/json" } });
}

function deliver(run: WatchRun) {
  applyWatchRunUpdatedEvent({ project_id: pid, watch_id: wid, run_id: run.run_id, revision: run.sequence, run });
}

afterEach(() => {
  retainProjectWatchesProject(null);
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

it("orders run events independently of watch edits and survives stale responses, deletion and reconnect", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(start));
  const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "test" });
  const pending = row(1, "pending");
  const fetchWindow = vi.fn(async () => response(1, [pending], { ...watch, recent_runs: [pending] }));
  vi.stubGlobal("fetch", fetchWindow);
  const view = () => projectWatchesFor(pid);
  await refreshProjectWatches(client, pid);
  expect(view().outstandingRuns).toEqual([pending]);
  let reply!: (res: Response) => void;
  fetchWindow.mockImplementationOnce(() => new Promise<Response>((resolve) => { reply = resolve; }));
  const stale = refreshProjectWatches(client, pid);
  for (const run of [
    row(2, "queued"), row(3, "queued", { reserved_at: start }), row(4, "queued", { reserved_at: start, session_id: sid }),
    row(5, "pending", { session_id: sid }), row(6, "running", { session_id: sid, started_at: start }),
    row(7, "waiting_for_owner", { session_id: sid, started_at: start }), row(8, "running", { session_id: sid, started_at: start }),
  ]) {
    deliver(run);
    deliver(run);
    deliver(pending);
    expect(view().outstandingRuns).toEqual([run]);
    expect(view().standingById.get(wid)?.revision).toBe(1);
    expect(view().needsAttention).toBe(run.status === "waiting_for_owner");
  }
  applyWatchUpdatedEvent({ action: "deleted", sequence: 9, watch_id: wid, project_id: pid, owner_kind: "person", revision: 2 });
  expect(view().outstandingRuns[0]?.watch_state).toBe("deleted");
  const ended = row(10, "failed", { session_id: sid, watch_state: "deleted", ended_at: start });
  deliver(ended);
  reply(response(1, [pending], watch));
  await stale;
  expect(view().standingWatches).toHaveLength(0);
  expect(view().outstandingRuns).toHaveLength(0);
  expect(view().recentlyEndedRuns).toEqual([ended]);
  retainProjectWatchesProject(null);
  const completed = row(11, "completed", {
    run_id: "00000000-0000-4000-8000-000000000105", watch_id: sid, watch_state: "completed", ended_at: start,
  });
  fetchWindow.mockImplementationOnce(async () => response(11, [completed, ended]));
  await refreshProjectWatches(client, pid);
  expect(view().recentlyEndedRuns).toHaveLength(2);
  vi.advanceTimersByTime(24 * 3600000);
  expect(view().recentlyEndedRuns).toHaveLength(0);
  invalidateWatchesForReconnect();
  expect(view().hydrated).toBe(false);
});

it("repairs a missing event from the current project client without waiting for another event", async () => {
  const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "test" });
  const missing = row(2, "running", { run_id: "00000000-0000-4000-8000-000000000106" });
  const newest = row(3, "queued");
  const fetchWindow = vi.fn(async () => response(3, [missing, newest], watch));
  fetchWindow.mockImplementationOnce(async () => response(1, [], watch));
  vi.stubGlobal("fetch", fetchWindow);
  await refreshProjectWatches(client, pid);
  deliver(newest);
  await vi.waitFor(() => expect(projectWatchesFor(pid).outstandingRuns).toHaveLength(2));
  expect(fetchWindow).toHaveBeenCalledTimes(2);
});

it("refreshes after a shared pre-reconnect request settles without further events", async () => {
  const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "test" });
  const running = row(2, "running", { session_id: sid, started_at: start });
  let reply!: (res: Response) => void;
  const fetchWindow = vi.fn(async () => response(2, [running], watch));
  fetchWindow.mockImplementationOnce(() => new Promise<Response>((resolve) => { reply = resolve; }));
  vi.stubGlobal("fetch", fetchWindow);
  const first = refreshProjectWatches(client, pid);
  invalidateWatchesForReconnect();
  const next = refreshProjectWatches(client, pid);
  reply(response(1, [], watch));
  await Promise.all([first, next]);
  await vi.waitFor(() => expect(projectWatchesFor(pid).outstandingRuns).toEqual([running]));
  expect(fetchWindow).toHaveBeenCalledTimes(2);
});

it("shows every run without an end, under the status the vocabulary ranks highest", () => {
  const statuses = [...Object.keys(WATCH_RUN_STATUS_GROUPS), "added_later"] as WatchRun["status"][];
  const open = (status: WatchRun["status"]) => status === "added_later" as string || isWatchRunStatusUnsettled(status);
  const rank = (status: WatchRun["status"]) => status === "added_later" as string ? -1 : statuses.indexOf(status);
  const project = (runs: WatchRun[]) => {
    const window = new RunWindow();
    for (const run of runs) window.merge(run);
    const view = window.project([watch], new Set(), () => {});
    window.dispose();
    return view;
  };
  const run = (status: WatchRun["status"], id: string) =>
    row(1, status, { run_id: id, ...(open(status) ? {} : { ended_at: new Date().toISOString() }) });
  for (const a of statuses) {
    expect(project([run(a, "a")]).outstandingRuns.map((r) => r.status)).toEqual(open(a) ? [a] : []);
    expect(project([row(1, a, { ended_at: new Date().toISOString() })]).recentlyEndedRuns).toHaveLength(isWatchRunStatusUnsettled(a) ? 0 : 1);
    for (const b of statuses) {
      const candidates = [a, b].filter(open).sort((x, y) => rank(y) - rank(x));
      expect(project([run(a, "a"), run(b, "b")]).standing[0]?.active_run?.status).toBe(candidates[0]);
    }
  }
});
