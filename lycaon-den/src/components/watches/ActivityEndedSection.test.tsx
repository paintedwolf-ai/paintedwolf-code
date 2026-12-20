// @vitest-environment jsdom
import { fireEvent, render, screen, within } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import type { WatchRun } from "../../api/types.ts";
import {
  applyWatchRunUpdatedEvent, applyWatchUpdatedEvent, projectWatchesFor, retainProjectWatchesProject,
} from "../../watches/watches-store.ts";
import { ActivityEndedSection } from "./ActivityEndedSection.tsx";

afterEach(() => {
  retainProjectWatchesProject(null);
  vi.useRealTimers();
});

it("retains one chat link per executed run across deletion and stale events until history expires", () => {
  const now = "2026-12-13T12:00:00Z";
  vi.useFakeTimers();
  vi.setSystemTime(new Date(now));
  const [expanded, setExpanded] = createSignal(false);
  const open = vi.fn();
  const active: WatchRun = {
    sequence: 1, run_id: "ran", watch_id: "watch", watch_name: "Review builds", project_id: "project",
    watch_state: "enabled", status: "running", session_id: "chat", scheduled_at: now, created_at: now,
    started_at: now, missed_count: 0, spend_limit_nano_usd: 2e9, allow_unpriced: false,
  };
  const deliver = (run: WatchRun) => {
    applyWatchRunUpdatedEvent({
      project_id: run.project_id, watch_id: run.watch_id, run_id: run.run_id, revision: run.sequence, run,
    });
    flush();
  };
  render(() => (
    <ActivityEndedSection expanded={expanded()} onToggle={() => setExpanded(value => !value)}
      endedProcesses={[]} endedRuns={projectWatchesFor("project").recentlyEndedRuns} onOpenSession={open} />
  ));
  deliver(active);
  expect(screen.queryByRole("region")).toBeNull();
  const completed: WatchRun = { ...active, sequence: 2, status: "completed", ended_at: now };
  deliver(completed);
  const toggle = screen.getByTestId("project-running-ended-toggle");
  expect(screen.queryByRole("list")).toBeNull();
  fireEvent.click(toggle);
  flush();
  const row = screen.getByTestId("activity-ended-run-ran");
  const button = within(row).getByRole("button");
  expect(row.textContent).toContain(active.watch_name);
  expect(row.textContent).toContain("Completed");
  expect(row.querySelector("[data-tip]")?.getAttribute("data-tip")).toBeTruthy();

  deliver({ ...completed, sequence: 3, run_id: "skipped", status: "skipped_busy",
    started_at: undefined, session_id: undefined });
  applyWatchUpdatedEvent({
    action: "deleted", sequence: 4, watch_id: "watch", project_id: "project", owner_kind: "person", revision: 2,
  });
  deliver(active);
  deliver(completed);
  expect(screen.getAllByRole("listitem")).toHaveLength(2);
  expect(within(screen.getByRole("list")).getAllByRole("button")).toEqual([button]);
  expect(within(screen.getByTestId("activity-ended-run-skipped")).queryByRole("button")).toBeNull();
  fireEvent.click(button);
  expect(open).toHaveBeenCalledExactlyOnceWith("chat");
  vi.advanceTimersByTime(24 * 60 * 60 * 1000);
  flush();
  expect(screen.queryByRole("region")).toBeNull();
});
