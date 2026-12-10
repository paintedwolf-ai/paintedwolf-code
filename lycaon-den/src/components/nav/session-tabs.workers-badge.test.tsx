import { describe, expect, it } from "vitest";
import { render, screen } from "@solidjs/testing-library";
import type { BoardView, Session, WorkerTask } from "../../api/types.ts";
import { toolApprovalFixture } from "../../chat/checkpoint/approval-test-fixtures.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createSessionTabs } from "./session-tabs.tsx";
import { TabBar } from "./TabBar.tsx";

function task(overrides: Partial<WorkerTask> & Pick<WorkerTask, "id">): WorkerTask {
  return {
    parent_session_id: "root-1",
    label: "implementer",
    agent_type: "implementer",
    status: "complete",
    created_at: "2026-12-01T00:00:00Z",
    ...overrides,
  };
}

describe("session-tabs Workers badge chip and accessible name", () => {
  it("shows a numeric count on the chip and 'Workers, 1 need you' as the accessible name, excluding other chats' nested workers", () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({
      id: "root-1",
      project_id: "proj-1",
      status: "idle",
      posture: "build",
      created_at: "2026-12-01T00:00:00Z",
      updated_at: "2026-12-01T00:00:00Z",
    } as Session);
    appStore.actions.setWorkers([
      task({
        label: "audit",
        id: "job-child",
        worker_record_id: "rec-child",
        worker_name: "audit",
        parent_session_id: "root-1",
        child_session_id: "child-1",
        status: "running",
      }),
      task({
        label: "sub-audit",
        id: "job-grandchild",
        worker_record_id: "rec-gc",
        worker_name: "sub-audit",
        parent_session_id: "child-1",
        parent_worker_name: "audit",
        child_session_id: "gc-1",
        status: "running",
      }),
      // Another chat's nested worker in the same store must be excluded.
      task({
        label: "other-sub",
        id: "job-other-nested",
        worker_record_id: "rec-other-gc",
        worker_name: "other-sub",
        parent_session_id: "other-child",
        parent_worker_name: "other-audit",
        child_session_id: "other-gc",
        status: "running",
      }),
    ]);
    appStore.actions.setPendingCheckpoints(
      "root-1",
      appStore.state.sessionViewEpoch,
      appStore.state.checkpointEventEpoch,
      [
      {
        checkpointId: "cp-gc",
        sessionId: "gc-1",
        kind: "tool_approval",
        status: "pending",
        issuedAt: "2026-12-01T00:01:00Z",
        tool_approval: toolApprovalFixture({ command: "git status" }),
      },
      {
        checkpointId: "cp-other-gc",
        sessionId: "other-gc",
        kind: "tool_approval",
        status: "pending",
        issuedAt: "2026-12-01T00:02:00Z",
        tool_approval: toolApprovalFixture({ command: "git diff" }),
      },
    ]);

    render(() => {
      const { tabs } = createSessionTabs({
        appStore,
        sessionId: () => "root-1",
        selectedWorkerId: () => null,
        onOpenWorker: () => {},
        worklogOpen: () => false,
        onOpenWorklog: () => {},
      });
      return <TabBar tabs={tabs()} />;
    });

    const chip = screen.getByTestId("tab-workers");
    expect(chip.getAttribute("aria-label")).toBe("Workers, 1 need you");
    expect(chip.classList.contains("tabs__chip--active")).toBe(true);
    const badge = chip.querySelector(".tabs__chip-badge");
    expect(badge?.textContent).toBe("1");
  });

  it("shows a numeric count and 'Workers, 1 running' without active styling when a worker is asking", () => {
    const appStore = createAppStore();
    appStore.actions.setWorkers([
      task({
        label: "scout",
        id: "job-ask",
        worker_record_id: "rec-ask",
        worker_name: "scout",
        parent_session_id: "root-1",
        child_session_id: "child-ask",
        status: "waiting",
      }),
      // Another chat's nested running worker must not inflate the running count.
      task({
        label: "other-sub",
        id: "job-other-nested",
        worker_record_id: "rec-other-gc",
        worker_name: "other-sub",
        parent_session_id: "other-child",
        parent_worker_name: "other-audit",
        status: "running",
      }),
    ]);
    appStore.actions.setBoard({
      session_id: "root-1",
      project_id: "proj-1",
      workers: [
        {
          worker_id: "rec-ask",
          name: "scout",
          agent_type: "implementer",
          child_session_id: "child-ask",
          latest_job_id: "job-ask",
          state: "asking",
        },
      ],
    } as unknown as BoardView);

    render(() => {
      const { tabs } = createSessionTabs({
        appStore,
        sessionId: () => "root-1",
        selectedWorkerId: () => null,
        onOpenWorker: () => {},
        worklogOpen: () => false,
        onOpenWorklog: () => {},
      });
      return <TabBar tabs={tabs()} />;
    });

    const chip = screen.getByTestId("tab-workers");
    expect(chip.getAttribute("aria-label")).toBe("Workers, 1 running");
    expect(chip.classList.contains("tabs__chip--active")).toBe(false);
    const badge = chip.querySelector(".tabs__chip-badge");
    expect(badge?.textContent).toBe("1");
  });
});
