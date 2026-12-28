// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, expect, it, vi } from "vitest";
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

it("ranks distinct concurrent runs by unsettled priority for standing.active_run while sorting outstandingRuns by schedule", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(start));
  const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "test" });

  // Older higher-priority runs must still win standing.active_run over newer lower-priority or final runs,
  // regardless of arrival order, while outstandingRuns stays ordered ascending by scheduled_at.
  const waiting = row(1, "waiting_for_owner", {
    run_id: "00000000-0000-4000-8000-000000000301",
    scheduled_at: "2026-12-01T11:30:00Z",
    created_at: "2026-12-01T11:30:00Z",
  });
  const running = row(2, "running", {
    run_id: "00000000-0000-4000-8000-000000000302",
    scheduled_at: "2026-12-01T11:10:00Z",
    created_at: "2026-12-01T11:10:00Z",
  });
  const queued = row(3, "queued", {
    run_id: "00000000-0000-4000-8000-000000000303",
    scheduled_at: "2026-12-01T11:40:00Z",
    created_at: "2026-12-01T11:40:00Z",
  });
  const pending = row(4, "pending", {
    run_id: "00000000-0000-4000-8000-000000000304",
    scheduled_at: "2026-12-01T11:50:00Z",
    created_at: "2026-12-01T11:50:00Z",
  });
  const finalCompleted = row(5, "completed", {
    run_id: "00000000-0000-4000-8000-000000000305",
    scheduled_at: "2026-12-01T11:55:00Z",
    created_at: "2026-12-01T11:55:00Z",
    ended_at: "2026-12-01T11:56:00Z",
  });

  for (const input of [
    [pending, queued, running, waiting, finalCompleted],
    [finalCompleted, waiting, running, queued, pending],
  ]) {
    retainProjectWatchesProject(null);
    const fetchWindow = vi.fn(async () => response(5, input, watch));
    vi.stubGlobal("fetch", fetchWindow);
    await refreshProjectWatches(client, pid);
    const projected = projectWatchesFor(pid);
    const standing = projected.standingById.get(wid);

    expect(standing?.active_run?.run_id).toBe(waiting.run_id);
    expect(standing?.recent_runs?.map((r) => r.run_id)).toEqual([
      waiting.run_id,
      running.run_id,
      queued.run_id,
      pending.run_id,
      finalCompleted.run_id,
    ]);
    // outstandingRuns excludes final runs and sorts ascending by scheduled_at, not priority.
    expect(projected.outstandingRuns.map((r) => r.run_id)).toEqual([
      running.run_id,
      waiting.run_id,
      queued.run_id,
      pending.run_id,
    ]);
  }
});

it("expires staggered ended runs independently at each 24h boundary and arms the next wake without refresh", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-12-01T12:00:00.000Z"));
  const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "test" });

  const earlier = row(1, "failed", {
    run_id: "00000000-0000-4000-8000-000000000401",
    ended_at: "2026-12-01T11:00:00.000Z",
  });
  const later = row(2, "completed", {
    run_id: "00000000-0000-4000-8000-000000000402",
    ended_at: "2026-12-01T11:30:00.000Z",
  });
  const fetchWindow = vi.fn(async () => response(2, [later, earlier], watch));
  vi.stubGlobal("fetch", fetchWindow);
  await refreshProjectWatches(client, pid);

  const view = () => projectWatchesFor(pid);
  expect(view().recentlyEndedRuns.map((r) => r.run_id)).toEqual([later.run_id, earlier.run_id]);
  expect(view().standingById.get(wid)?.recent_runs?.map((r) => r.run_id)).toEqual([later.run_id, earlier.run_id]);

  // 1ms before earlier run expires (23h from 12:00Z = 2026-12-02T11:00:00Z).
  vi.advanceTimersByTime(23 * 3_600_000 - 1);
  expect(view().recentlyEndedRuns.map((r) => r.run_id)).toEqual([later.run_id, earlier.run_id]);

  // Exact first boundary: earlier run expires, later run stays, and next wake timer is armed.
  vi.advanceTimersByTime(1);
  expect(view().recentlyEndedRuns.map((r) => r.run_id)).toEqual([later.run_id]);
  expect(view().standingById.get(wid)?.recent_runs?.map((r) => r.run_id)).toEqual([later.run_id]);
  expect(fetchWindow).toHaveBeenCalledTimes(1);

  // 1ms before later run expires (30m later).
  vi.advanceTimersByTime(30 * 60_000 - 1);
  expect(view().recentlyEndedRuns.map((r) => r.run_id)).toEqual([later.run_id]);

  // Exact second boundary: later run expires automatically without refresh.
  vi.advanceTimersByTime(1);
  expect(view().recentlyEndedRuns).toHaveLength(0);
  expect(view().standingById.get(wid)?.recent_runs).toHaveLength(0);
  expect(fetchWindow).toHaveBeenCalledTimes(1);
});

it("matches shared cross-language active_run projection cases in both forward and reversed input order", () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(start));
  const fixturePath = resolve(import.meta.dirname, "../../../schemas/fixtures/watch-active-run-cases.json");
  const fixture = JSON.parse(readFileSync(fixturePath, "utf8")) as {
    cases: Array<{
      name: string;
      runs: Array<{
        run_id: string;
        status: WatchRun["status"];
        scheduled_at: string;
        created_at: string;
        ended_at?: string;
      }>;
      expected_active_run_id: string | null;
    }>;
  };
  expect(fixture.cases.length).toBeGreaterThan(0);

  for (const tc of fixture.cases) {
    const runs = tc.runs.map((r, index) =>
      row(index + 1, r.status, {
        run_id: r.run_id,
        scheduled_at: r.scheduled_at,
        created_at: r.created_at,
        ...(r.ended_at ? { ended_at: r.ended_at } : {}),
      }),
    );
    for (const input of [runs, [...runs].reverse()]) {
      const win = new RunWindow();
      for (const r of input) win.merge(r);
      const projected = win.project([watch], new Set(), () => {});
      win.dispose();
      const activeId = projected.standing[0]?.active_run?.run_id ?? null;
      expect(activeId, `${tc.name}`).toBe(tc.expected_active_run_id);
    }
  }
});
