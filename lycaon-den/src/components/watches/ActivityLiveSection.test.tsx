// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flush } from "solid-js";
import { render, screen } from "@solidjs/testing-library";
import { ActivityLiveSection } from "./ActivityLiveSection.tsx";
import type { ActivityActions } from "./activity-actions.ts";
import type { ProjectBackgroundChatGroup } from "../../project/project-background-store.ts";

afterEach(() => {
  vi.useRealTimers();
  document.body.replaceChildren();
});

describe("ActivityLiveSection relative time clock", () => {
  it("updates Started just now on the shared minute clock without external changes", async () => {
    vi.useFakeTimers();
    const startMs = Date.parse("2026-07-04T12:00:00.000Z");
    vi.setSystemTime(startMs);

    const runningGroups: ProjectBackgroundChatGroup[] = [
      {
        sessionId: "sess-1",
        sessionTitle: "Build check",
        sessionArchived: false,
        processes: [
          {
            process_id: "proc-1",
            session_id: "sess-1",
            session_archived: false,
            running: true,
            command: "npm run dev",
            working_dir: "/workspace/app",
            started_at: new Date(startMs).toISOString(),
            ports: [],
          },
        ],
      },
    ];
    const actions: ActivityActions = {
      busy: () => false,
      error: () => null,
      run: async () => {},
    };

    render(() => (
      <ActivityLiveSection
        actions={actions}
        runningGroups={runningGroups}
        liveAgentWatches={[]}
        outstandingRuns={[]}
        standingById={new Map()}
        highlightedSessionId={null}
        isDisconnected={false}
        isStopping={() => false}
        stopError={() => null}
        client={() => null}
        onStopProcess={() => {}}
        onOpenSession={() => {}}
        onSelectStandingWatch={() => {}}
        onPrefillFromAgentWatch={() => {}}
      />
    ));

    flush();
    const started = screen.getByTestId("project-running-started-proc-1");
    expect(started.textContent).toContain("Started just now");

    await vi.advanceTimersByTimeAsync(65_000);
    flush();
    expect(started.textContent).toContain("Started 1m ago");
  });
});
