import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import type { JSX } from "@solidjs/web";
import { WorklogPanel } from "./WorklogPanel.tsx";
import { loadFailed, loaded, loading, unloaded } from "../../store/load-state.ts";
import { installLiveRegionBridge } from "../../platform/desktop/live-region-bridge.ts";
import { ContextDrawerHost } from "../shell/ContextDrawer.tsx";
import type { BoardView, Message } from "../../api/types.ts";
import { toolApprovalFixture } from "../../chat/checkpoint/approval-test-fixtures.ts";

const findings = {
  findings: [
    { agent: "implementer", summary: "Score class lives in score.py", ref: "score.py" },
  ],
  revision: 1,
};

const board: BoardView = {
  summary: "ok",
  repo: { languages: [], file_count: 0, generated_at: "2026-01-01T00:00:00Z" },
  workers: [
    {
      name: "builtins",
      agent_type: "implementer",
      state: "working",
      latest_job_id: "job-a",
      reservations: ["shellsim/builtins.py"],
    },
  ],
  cost: null,
  pack_content_hash: "hash",
  detail_level: "compact",
  board: "",
  board_chars: 0,
  truncated: false,
  generated_at: "2026-01-01T00:00:00Z",
  now_line: "now",
};

const progressMessages: Message[] = [
  {
    id: "pu-1",
    role: "system", origin: "host" as const, authority: "system" as const, trust_tier: "trusted" as const,
    content: "",
    kind: "progress_update",
    ord: 1,
    created_at: "2026-01-01T00:00:01Z",
    progress_update: {
      initial: true,
      steps: [
        { state: "pending", label: "Wire login form" },
        { state: "pending", label: "Add tests" },
      ],
    },
  },
  {
    id: "pu-2",
    role: "system", origin: "host" as const, authority: "system" as const, trust_tier: "trusted" as const,
    content: "",
    kind: "progress_update",
    ord: 2,
    created_at: "2026-01-01T00:00:02Z",
    progress_update: {
      initial: false,
      changes: [
        { kind: "done", label: "Wire login form", state: "done" },
        {
          kind: "updated",
          label: "Verify build",
          prev_label: "Add tests",
          state: "pending",
        },
      ],
    },
  },
  {
    id: "pc-1",
    role: "system", origin: "host" as const, authority: "system" as const, trust_tier: "trusted" as const,
    content: "",
    kind: "progress_complete",
    ord: 3,
    created_at: "2026-01-01T00:00:03Z",
    progress_complete: {
      steps: [
        { state: "done", label: "Wire login form" },
        { state: "done", label: "Verify build" },
      ],
    },
  },
];

function renderInChatStage(children: () => JSX.Element) {
  return render(() => (
    <ContextDrawerHost>
      <div class="den-shell-stage--chat den-shell-stage">
        <header>Chat tabs</header>
        <main>{children()}</main>
      </div>
    </ContextDrawerHost>
  ));
}

describe("WorklogPanel", () => {

  it("keeps exact finding detail in a collapsed disclosure", () => {
    const body = "type Scene = {\n  text: string;\n}";
    renderInChatStage(() => <WorklogPanel open findings={loaded({ findings: [{ id: 1, agent: "implementer", summary: "Scene interface", ref: "scene.ts", body, has_body: true }], revision: 1 })} onClose={() => undefined} />);
    const detail = screen.getByTestId("details").closest("details");
    expect(detail).toBeTruthy();
    expect(detail?.open).toBe(false);
    expect(detail?.querySelector("p")?.textContent).toBe(body);
  });
  it("renders findings and reservations", () => {
    renderInChatStage(() => (
      <WorklogPanel
        open
        findings={loaded(findings)}
        board={board}
        onClose={() => undefined}
      />
    ));
    expect(screen.getByTestId("worklog-panel")).toBeTruthy();
    expect(screen.getByTestId("worklog-finding-row")).toBeTruthy();
    expect(screen.getByTestId("worklog-reservation-path")).toBeTruthy();
    expect(screen.getByText("Score class lives in score.py")).toBeTruthy();
    expect(screen.getByText("shellsim/builtins.py")).toBeTruthy();
  });

  it("renders a chronological progress change log", () => {
    renderInChatStage(() => (
      <WorklogPanel
        open
        findings={loaded(findings)}
        messages={progressMessages}
        onClose={() => undefined}
      />
    ));
    const rows = screen.getAllByTestId("worklog-progress-row");
    expect(rows).toHaveLength(6);
    expect(rows[0]?.textContent).toContain("Created");
    expect(rows[0]?.textContent).toContain("Wire login form");
    expect(rows[2]?.textContent).toContain("Done");
    expect(rows[3]?.textContent).toContain("Add tests → Verify build");
    expect(rows[4]?.textContent).toContain("Completed");
    expect(rows[5]?.textContent).toContain("Completed");
    expect(rows[5]?.textContent).toContain("Verify build");
  });

  it("shows independent empty states for findings, reservations, and progress and clears only the populated section", () => {
    const emptyBoard: BoardView = {
      ...board,
      workers: [{ ...board.workers![0]!, state: "idle", reservations: [] }],
    };
    const unrelatedMessage: Message = {
      id: "user-1",
      role: "user",
      origin: "user",
      authority: "user",
      trust_tier: "trusted",
      content: "hello",
      ord: 1,
      created_at: "2026-01-01T00:00:01Z",
    };
    const sectionOf = (name: string) => {
      const el = document.querySelector(`[data-section="${name}"]`);
      expect(el).toBeTruthy();
      return el as HTMLElement;
    };

    const { unmount: unmountAllEmpty } = renderInChatStage(() => (
      <WorklogPanel
        open
        board={emptyBoard}
        messages={[unrelatedMessage]}
        findings={loaded({ findings: [], revision: 0 })}
        onClose={() => undefined}
      />
    ));
    expect(screen.getByTestId("worklog-findings-empty")).toBeTruthy();
    expect(sectionOf("reservations").textContent).toContain("No path reservations yet.");
    expect(sectionOf("progress").textContent).toContain("No progress changes yet.");
    unmountAllEmpty();

    const { unmount: unmountFindingsOnly } = renderInChatStage(() => (
      <WorklogPanel
        open
        board={emptyBoard}
        messages={[unrelatedMessage]}
        findings={loaded(findings)}
        onClose={() => undefined}
      />
    ));
    expect(screen.queryByTestId("worklog-findings-empty")).toBeNull();
    expect(sectionOf("findings").textContent).toContain("Score class lives in score.py");
    expect(sectionOf("reservations").textContent).toContain("No path reservations yet.");
    expect(sectionOf("progress").textContent).toContain("No progress changes yet.");
    unmountFindingsOnly();

    const { unmount: unmountReservationsOnly } = renderInChatStage(() => (
      <WorklogPanel
        open
        board={board}
        messages={[unrelatedMessage]}
        findings={loaded({ findings: [], revision: 0 })}
        onClose={() => undefined}
      />
    ));
    expect(sectionOf("reservations").textContent).toContain("shellsim/builtins.py");
    expect(screen.getByTestId("worklog-findings-empty")).toBeTruthy();
    expect(sectionOf("progress").textContent).toContain("No progress changes yet.");
    unmountReservationsOnly();

    const { unmount: unmountProgressOnly } = renderInChatStage(() => (
      <WorklogPanel
        open
        board={emptyBoard}
        messages={progressMessages}
        findings={loaded({ findings: [], revision: 0 })}
        onClose={() => undefined}
      />
    ));
    expect(sectionOf("progress").textContent).toContain("Wire login form");
    expect(screen.getByTestId("worklog-findings-empty")).toBeTruthy();
    expect(sectionOf("reservations").textContent).toContain("No path reservations yet.");
    unmountProgressOnly();
  });

  it("keeps findings empty state mutually exclusive with pending, populated, and failed states", () => {
    const prior = loaded(findings);
    const states = [
      { label: "unloaded", value: unloaded<typeof findings>(), expectEmpty: false, expectRow: false, expectError: false },
      { label: "loading", value: loading<typeof findings>(), expectEmpty: false, expectRow: false, expectError: false },
      { label: "loaded empty", value: loaded({ findings: [], revision: 0 }), expectEmpty: true, expectRow: false, expectError: false },
      { label: "loaded populated", value: prior, expectEmpty: false, expectRow: true, expectError: false },
      { label: "failed without data", value: loadFailed<typeof findings>("network down"), expectEmpty: false, expectRow: false, expectError: true },
      { label: "failed with retained rows", value: loadFailed("refresh failed", prior), expectEmpty: false, expectRow: true, expectError: true },
    ];
    for (const tc of states) {
      const { unmount } = renderInChatStage(() => (
        <WorklogPanel open findings={tc.value} onClose={() => undefined} />
      ));
      const findingsSection = document.querySelector(`[data-section="findings"]`) as HTMLElement;
      expect(Boolean(screen.queryByTestId("worklog-findings-empty")), tc.label).toBe(tc.expectEmpty);
      expect(findingsSection.textContent?.includes("Score class lives in score.py") ?? false, tc.label).toBe(tc.expectRow);
      expect(Boolean(screen.queryByTestId("worklog-findings-load-error")), tc.label).toBe(tc.expectError);
      unmount();
    }
  });

  it("announces a findings refresh that fails while the panel is open", async () => {
    const prior = loaded(findings);
    const [value, setValue] = createSignal(prior);
    renderInChatStage(() => <WorklogPanel open findings={value()} onClose={() => undefined} />);
    const announce = vi.fn();
    const stop = installLiveRegionBridge(document.body, announce);
    try {
      setValue(loadFailed("refresh failed", prior));
      flush();
      await vi.waitFor(() => expect(announce).toHaveBeenCalledWith(
        expect.stringContaining("refresh findings"), "polite",
      ));
    } finally {
      stop();
    }
  });

  it("links a worker approval entry to the child checkpoint", () => {
    const onOpen = vi.fn();
    renderInChatStage(() => (
      <WorklogPanel
        open
        findings={loaded(findings)}
        board={board}
        workers={[
          {
            label: "implementer",
            id: "job-a",
            child_session_id: "child-a",
            parent_session_id: "parent-a",
            agent_type: "implementer",
            status: "running",
            created_at: "2026-01-01T00:00:00Z",
          },
        ]}
        pendingCheckpoints={[
          {
            checkpointId: "checkpoint-a",
            sessionId: "child-a",
            kind: "tool_approval",
            status: "pending",
            tool_approval: toolApprovalFixture({ command: "git push origin main" }),
          },
        ]}
        onOpenWorkerCheckpoint={onOpen}
        onClose={() => undefined}
      />
    ));
    const row = screen.getByTestId("worklog-worker-approval");
    expect(row.textContent).toContain("Worker needs approval");
    expect(row.textContent).toContain("git push origin main");
    fireEvent.click(screen.getByRole("button", { name: /Worker needs approval/i }));
    expect(onOpen).toHaveBeenCalledWith("job-a", "checkpoint-a");
  });

  it("is not mounted when closed", () => {
    renderInChatStage(() => (
      <WorklogPanel
        open={false}
        findings={loaded(findings)}
        onClose={() => undefined}
      />
    ));
    expect(screen.queryByTestId("worklog-panel")).toBeNull();
  });

  it("uses contextual drawer chrome without a backdrop", () => {
    renderInChatStage(() => (
      <WorklogPanel open findings={loaded(findings)} onClose={() => undefined} />
    ));
    const panel = screen.getByTestId("worklog-panel");
    // A named dialog in its pane, never modal: the sibling split pane stays reachable.
    expect(panel.getAttribute("role")).toBe("dialog");
    expect(panel.getAttribute("aria-modal")).toBeNull();
    expect(panel.getAttribute("aria-labelledby")).toBe("worklog-drawer-title");
    expect(panel.querySelector("#worklog-drawer-title")).not.toBeNull();
    expect(screen.queryByTestId("worklog-panel-backdrop")).toBeNull();
    expect(panel.querySelector(".den-context-drawer-scroll")).toBeTruthy();
    expect(panel.querySelector(".den-worker-transcript-pane")).toBeTruthy();
    expect(
      panel.querySelectorAll(".den-worker-transcript-section-summary"),
    ).toHaveLength(4);
  });

  it("stays open on outside pointerdown until its close control is used", () => {
    const onClose = vi.fn();
    renderInChatStage(() => (
      <WorklogPanel open findings={loaded(findings)} onClose={onClose} />
    ));
    fireEvent.pointerDown(document.body);
    expect(onClose).not.toHaveBeenCalled();
    expect(screen.getByTestId("worklog-panel")).toBeTruthy();
  });

  it("a failed findings read never renders as \"No worker findings yet.\"", () => {
    renderInChatStage(() => (
      <WorklogPanel
        open
        findings={loadFailed(new Error("sidecar restarting"))}
        onClose={() => undefined}
      />
    ));
    expect(screen.queryByTestId("worklog-findings-empty")).toBeNull();
    expect(screen.getByTestId("worklog-findings-load-error")).toBeTruthy();
  });
});
