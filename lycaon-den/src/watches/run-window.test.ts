// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, expect, it, vi } from "vitest";
import { createLycaonClient } from "../api/client-impl.ts";
import type { ProjectWatchSnapshot, StandingWatch, WatchRun } from "../api/types.ts";
import {
  applyWatchRunUpdatedEvent, applyWatchUpdatedEvent, invalidateWatchesForReconnect,
  projectWatchesFor, refreshProjectWatches, retainProjectWatchesProject,
} from "./watches-store.ts";
import { RunWindow } from "./run-window.ts";

type ActiveRunCase = {
  name: string;
  runs: Array<Pick<WatchRun, "run_id" | "status" | "scheduled_at" | "created_at" | "ended_at">>;
  expected_active_run_id: string | null;
};
// The host answers the same cases in lycaon/internal/watch/run_projection_test.go.
const activeRunCases = (JSON.parse(
  readFileSync(resolve(__dirname, "../../../schemas/fixtures/watch-active-run-cases.json"), "utf8"),
) as { cases: ActiveRunCase[] }).cases;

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

it("selects the host's highest-ranked outstanding run as active_run and expires ended runs independently", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-12-01T12:00:00Z"));
  const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "test" });
  const olderWaiting = row(1, "waiting_for_owner", {
    run_id: "00000000-0000-4000-8000-000000000201",
    scheduled_at: "2026-12-01T10:00:00Z",
  });
  const newerPending = row(2, "pending", {
    run_id: "00000000-0000-4000-8000-000000000202",
    scheduled_at: "2026-12-01T11:00:00Z",
  });
  const newerWaiting = row(5, "waiting_for_owner", {
    run_id: "00000000-0000-4000-8000-000000000205",
    scheduled_at: "2026-12-01T10:15:00Z",
  });
  const endedEarly = row(3, "completed", {
    run_id: "00000000-0000-4000-8000-000000000203",
    scheduled_at: "2026-12-01T08:00:00Z",
    ended_at: "2026-12-01T09:00:00Z",
  });
  const endedLate = row(4, "completed", {
    run_id: "00000000-0000-4000-8000-000000000204",
    scheduled_at: "2026-12-01T10:30:00Z",
    ended_at: "2026-12-01T11:30:00Z",
  });
  vi.stubGlobal("fetch", vi.fn(async () => response(5, [endedLate, olderWaiting, endedEarly, newerPending, newerWaiting], watch)));
  await refreshProjectWatches(client, pid);

  const view = () => projectWatchesFor(pid);
  // A run waiting for its owner outranks a newer pending one; among equals the newest leads.
  expect(view().standingById.get(wid)?.active_run?.run_id).toBe(newerWaiting.run_id);
  expect(view().recentlyEndedRuns.map((r) => r.run_id)).toEqual([endedLate.run_id, endedEarly.run_id]);

  // First ended run expires at 2026-12-02T09:00:00Z while the second stays visible.
  vi.advanceTimersByTime(21 * 3_600_000);
  expect(view().recentlyEndedRuns.map((r) => r.run_id)).toEqual([endedLate.run_id]);

  // Second ended run expires at 2026-12-02T11:30:00Z.
  vi.advanceTimersByTime(2.5 * 3_600_000);
  expect(view().recentlyEndedRuns).toEqual([]);
});

it.each(activeRunCases)("picks the active run the host picks: $name", ({ runs, expected_active_run_id }) => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(start));
  const events = runs.map((run, index) => row(index + 1, run.status, run));
  for (const arrival of [events, [...events].reverse()]) {
    const window = new RunWindow();
    for (const run of arrival) window.merge(run);
    const [standing] = window.project([watch], new Set(), () => {}).standing;
    window.dispose();
    expect(standing?.active_run?.run_id ?? null).toBe(expected_active_run_id);
  }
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
