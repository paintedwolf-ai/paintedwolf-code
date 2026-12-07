import { stubClient } from "../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { reconcileActiveScope } from "./session-reconcile.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { Session, SessionBootstrap } from "../../api/types.ts";

function makeSession(): Session {
  return {
    mode: "agent",
    started: true,
    root_session_id: "session",
    id: "session",
    owner_person_id: "owner",
    activity_at: "2026-09-28T00:00:00Z",
    project_id: "project",
    posture: "build",
    status: "idle",
    created_at: "2026-09-28T00:00:00Z",
    updated_at: "2026-09-28T00:00:00Z",
  };
}

function makeBootstrap(session: Session): SessionBootstrap {
  return {
    event_cursor: "cursor-1",
    session,
    transcript: { messages: [], turn_clocks: {}, turn_loads: {}, watermark: 0 },
    progress: { steps: [], revision: 0 },
    turn_clock: { session_id: session.id, active_ms: 0, work_ms: 0, running: false },
    findings: { findings: [], revision: 0 },
    queue: { queue_items: [], hold: false, sending: false, revision: 0 },
    coordinator: {},
    background_outputs: [],
    previews: [],
    workers: [],
    checkpoints: [],
  };
}

describe("refreshCodeScanCache via reconcileActiveScope", () => {
  it("clears cached scan when the row no longer exists", async () => {
    const store = createAppStore();
    const session = makeSession();
    store.actions.setCurrentSession(session);
    store.actions.addCodeScan({
      scan_id: "scan-old",
      status: "complete",
      categories: ["sast"],
      findings_count: 0,
      long_running: false,
    });
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => makeBootstrap(session)),
      getActiveWorkflowRun: vi.fn(async () => null),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
      getCodeScan: vi.fn(async () => {
        throw new LycaonApiError("missing", 404, "scan_not_found");
      }),
    });

    await reconcileActiveScope(store, client, [], { resumeEvents: false });
    await vi.waitFor(() => {
      expect(client.getCodeScan).toHaveBeenCalledWith("project", "scan-old", "summary");
      expect(store.state.latestCodeScan).toBeUndefined();
    });
  });

  it("keeps cached scan when the row still exists", async () => {
    const store = createAppStore();
    const session = makeSession();
    store.actions.setCurrentSession(session);
    store.actions.addCodeScan({
      scan_id: "scan-live",
      status: "complete",
      categories: ["sast"],
      findings_count: 2,
      long_running: false,
    });
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => makeBootstrap(session)),
      getActiveWorkflowRun: vi.fn(async () => null),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
      getCodeScan: vi.fn(async () => ({
        id: "scan-live",
        status: "complete",
        categories: ["sast"],
      })),
    });

    await reconcileActiveScope(store, client, [], { resumeEvents: false });
    await vi.waitFor(() => {
      expect(client.getCodeScan).toHaveBeenCalledWith("project", "scan-live", "summary");
    });
    expect(store.state.latestCodeScan?.scan_id).toBe("scan-live");
  });
});
