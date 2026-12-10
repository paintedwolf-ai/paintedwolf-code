import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { WorkerHistoryResponse, WorkerTask } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "../../platform/navigation/open-source.ts";
import { WorkerTranscript } from "./WorkerTranscript.tsx";

const copyMock = vi.fn().mockResolvedValue(true);
vi.mock("../../utils/clipboard.ts", () => ({
  copyTextToClipboard: (...args: unknown[]) => copyMock(...args),
}));

const addToChatSpy = vi.fn().mockResolvedValue({ status: "added" });
vi.mock("../../chat/composer/add-to-chat.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../chat/composer/add-to-chat.ts")>();
  return {
    ...actual,
    addToChat: (...args: unknown[]) => addToChatSpy(...args),
  };
});

describe("WorkerTranscript selected-round detail (WW01)", () => {
  afterEach(() => {
    setLycaonClientForTest(null);
    resetOpenSourceForTests();
    copyMock.mockClear();
    addToChatSpy.mockClear();
  });

  it("shows round 1 summary, grounding, Copy job ID, Open evidence, Add to chat, and promotion-gated Open merged file with parent transcript unloaded", async () => {
    const appStore = createAppStore();
    // Parent transcript is deliberately empty (unloaded).
    expect(appStore.state.messages).toHaveLength(0);

    const openSink = vi.fn();
    registerOpenSourceSink(openSink);
    registerOpenSourceProjectLookup(() => ({
      roots: [{ id: "root-1", path: "/repo", is_primary: true }],
    }));

    const historyResponse: WorkerHistoryResponse = {
      worker_id: "rec-1",
      name: "audit",
      agent_type: "implementer",
      state: "idle",
      rounds: [
        {
          ordinal: 1,
          worker_id: "job-r1",
          status: "complete",
          result_disposition: "landed",
          result: {
            summary: "Round 1 summary fallback",
            change_report: { changed_paths: ["src/config.ts"] },
          },
          worker_summary: {
            worker_id: "job-r1",
            child_session_id: "child-1",
            agent_type: "implementer",
            status: "complete",
            envelope: "Round 1 host-persisted summary.",
            grounding: {
              traced: true,
              checks: [{ id: "check-1", label: "Source citations verified", kind: "citation", status: "passed" }],
            },
          },
          created_at: "2026-12-01T00:00:00Z",
          settled_at: "2026-12-01T00:01:00Z",
        },
        {
          ordinal: 2,
          worker_id: "job-r2",
          status: "complete",
          result_disposition: "open",
          result: {
            summary: "Round 2 summary fallback",
            change_report: { changed_paths: ["src/other.ts"] },
          },
          worker_summary: {
            worker_id: "job-r2",
            child_session_id: "child-1",
            agent_type: "implementer",
            status: "open",
            envelope: "Round 2 host-persisted summary.",
          },
          created_at: "2026-12-01T00:02:00Z",
          settled_at: "2026-12-01T00:03:00Z",
        },
      ],
      messages: [],
    };

    const getWorkerHistory = vi.fn().mockResolvedValue(historyResponse);
    setLycaonClientForTest({ getWorkerHistory } as never);

    const worker: WorkerTask = {
      label: "audit",
      id: "job-r2",
      worker_record_id: "rec-1",
      worker_name: "audit",
      round: 2,
      project_id: "proj-1",
      parent_session_id: "sess-1",
      child_session_id: "child-1",
      agent_type: "implementer",
      status: "complete",
      merge_status: "pending",
      brief: "Audit imports",
      created_at: "2026-12-01T00:02:00Z",
    };

    render(() => (
      <WorkerTranscript
        workerId={worker.id}
        workers={[worker]}
        appStore={appStore}
        projectDir="/repo"
        rootRefs={[{ id: "root-1", path: "/repo", is_primary: true }]}
      />
    ));

    await waitFor(() => {
      expect(screen.getByTestId("worker-selected-round-summary").textContent).toBe(
        "Round 2 host-persisted summary.",
      );
    });

    // Round 2 is not promoted, so Open merged file is absent while Add to chat is present.
    expect(screen.queryByTestId("worker-changed-path-open-merged")).toBeNull();
    expect(screen.getByTestId("worker-changed-path-add-to-chat")).toBeTruthy();

    // Switch to Round 1: shows Round 1's summary, grounding, Copy job ID for job-r1, Add to chat, and Open merged file.
    fireEvent.click(screen.getByTestId("worker-round-select-1"));
    await waitFor(() => {
      expect(screen.getByTestId("worker-selected-round-summary").textContent).toBe(
        "Round 1 host-persisted summary.",
      );
    });

    expect(screen.getByTestId("worker-evidence-section").getAttribute("data-evidence-outcome")).toBe("traced");

    fireEvent.click(screen.getByTestId("worker-detail-copy-job-id"));
    expect(copyMock).toHaveBeenCalledWith("job-r1");

    fireEvent.click(screen.getByTestId("worker-changed-path-add-to-chat"));
    expect(addToChatSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        kind: "path-file",
        projectId: "proj-1",
        rootId: "root-1",
        path: "src/config.ts",
        name: "config.ts",
      }),
      expect.anything(),
    );

    fireEvent.click(screen.getByTestId("worker-changed-path-open-merged"));
    await waitFor(() => {
      expect(openSink).toHaveBeenCalledWith(
        expect.objectContaining({
          projectId: "proj-1",
          rootId: "root-1",
          path: "src/config.ts",
        }),
      );
    });
    expect(openSink.mock.calls[0]?.[0]).not.toHaveProperty("jobId");
  });

  it("offers Open reviewed checkpoint for reviewer workers", async () => {
    const appStore = createAppStore();
    const reviewer: WorkerTask = {
      label: "reviewer-e",
      id: "job-rev",
      worker_record_id: "rec-rev",
      worker_name: "reviewer-e",
      project_id: "proj-1",
      parent_session_id: "sess-1",
      child_session_id: "child-rev",
      agent_type: "reviewer",
      status: "complete",
      review_of: "00000000-0000-4000-8000-0000000000a1",
      brief: "Review audit changes",
      created_at: "2026-12-01T00:04:00Z",
    };

    setLycaonClientForTest({
      getWorkerHistory: vi.fn().mockResolvedValue({
        worker_id: "rec-rev",
        name: "reviewer-e",
        agent_type: "reviewer",
        state: "idle",
        rounds: [
          {
            ordinal: 1,
            worker_id: "job-rev",
            status: "complete",
            review_of: "00000000-0000-4000-8000-0000000000a1",
            created_at: "2026-12-01T00:04:00Z",
          },
        ],
        messages: [],
      }),
    } as never);

    render(() => (
      <WorkerTranscript
        workerId={reviewer.id}
        workers={[reviewer]}
        appStore={appStore}
        projectDir="/repo"
      />
    ));

    const toggle = screen.getByTestId("worker-open-reviewed-checkpoint");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(toggle);
    await waitFor(() => {
      expect(toggle.getAttribute("aria-expanded")).toBe("true");
    });
  });
});
