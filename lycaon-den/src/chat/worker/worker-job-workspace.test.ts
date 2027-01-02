import { describe, expect, it, vi } from "vitest";
import { createRoot, createSignal, flush } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import type { WorkerWorkspaceDescriptor } from "../../api/types.ts";
import { createWorkerJobWorkspace } from "./worker-job-workspace.ts";

const descriptor = (incarnation?: string): WorkerWorkspaceDescriptor => ({
  workspace_key: "key-1", label: "worker-1", preparation: 1, binding_job_id: "job-1", state: "ready", roots: [],
  ...(incarnation ? { incarnation } : {}),
});

const ownFolder = { id: "job-1", status: "running", workspace_kind: "own_folder" } as const;
const absent = new LycaonApiError("none", 404, "worker_workspace_not_found");

describe("createWorkerJobWorkspace", () => {
  it("asks only about a started job with a folder of its own, and once however often the job reports", async () => {
    for (const workspace_kind of ["own_folder", "project", "reviewed_state", "unreadable", undefined] as const) {
      for (const status of ["pending", "running", "complete"] as const) {
        const host = { getWorkerJobWorkspace: vi.fn().mockResolvedValue(descriptor()) };
        const [job, setJob] = createSignal({ id: "job-1", status, workspace_kind });
        const dispose = createRoot((d) => {
          createWorkerJobWorkspace(() => host, () => "session-1", job);
          return d;
        });
        flush();
        for (let report = 0; report < 5; report++) {
          setJob({ id: "job-1", status, workspace_kind });
          await Promise.resolve();
          flush();
        }
        expect(host.getWorkerJobWorkspace).toHaveBeenCalledTimes(workspace_kind === "own_folder" && status !== "pending" ? 1 : 0);
        dispose();
      }
    }
  });

  it("finds a folder made after the job started, and stops asking once the job ended without one", async () => {
    vi.useFakeTimers();
    try {
      const host = { getWorkerJobWorkspace: vi.fn().mockRejectedValue(absent) };
      const [job, setJob] = createSignal<{ id: string; status: "running" | "complete"; workspace_kind: "own_folder" }>(ownFolder);
      let workspace!: () => unknown;
      const dispose = createRoot((d) => {
        workspace = createWorkerJobWorkspace(() => host, () => "session-1", job);
        return d;
      });
      flush();
      await vi.advanceTimersByTimeAsync(10_000);
      host.getWorkerJobWorkspace.mockResolvedValue(descriptor("inc-1"));
      await vi.advanceTimersByTimeAsync(60_000);
      flush();
      expect(workspace()).toEqual({ workspaceKey: "key-1", expectedIncarnation: "inc-1" });

      host.getWorkerJobWorkspace.mockReset().mockRejectedValue(absent);
      setJob({ ...ownFolder, status: "complete" });
      flush();
      await vi.advanceTimersByTimeAsync(300_000);
      flush();
      expect(workspace()).toBeUndefined();
      expect(host.getWorkerJobWorkspace).toHaveBeenCalledTimes(1);
      dispose();
    } finally { vi.useRealTimers(); }
  });

  it("selects the host's workspace and optional incarnation for the job", async () => {
    for (const incarnation of ["inc-1", undefined]) {
      const getWorkerJobWorkspace = vi.fn().mockResolvedValue(descriptor(incarnation));
      let workspace!: () => unknown;
      const dispose = createRoot((d) => {
        workspace = createWorkerJobWorkspace(() => ({ getWorkerJobWorkspace }), () => "session-1", () => ownFolder);
        return d;
      });
      flush();
      await vi.waitFor(() => {
        flush();
        expect(workspace()).toEqual(
          incarnation ? { workspaceKey: "key-1", expectedIncarnation: incarnation } : { workspaceKey: "key-1" },
        );
      });
      expect(getWorkerJobWorkspace).toHaveBeenCalledWith("session-1", "job-1", expect.any(AbortSignal));
      dispose();
    }
  });

  it("names no workspace when the host refuses, so the job's links refuse as reads do", async () => {
    const getWorkerJobWorkspace = vi.fn().mockRejectedValue(absent);
    let workspace!: () => unknown;
    const dispose = createRoot((d) => {
      workspace = createWorkerJobWorkspace(() => ({ getWorkerJobWorkspace }), () => "session-1", () => ownFolder);
      return d;
    });
    flush();
    await vi.waitFor(() => {
      expect(getWorkerJobWorkspace).toHaveBeenCalledWith("session-1", "job-1", expect.any(AbortSignal));
    });
    await Promise.resolve();
    flush();
    expect(workspace()).toBeUndefined();
    dispose();
  });

  it("asks again until the host can tell, and stops with its reader", async () => {
    vi.useFakeTimers();
    try {
      const unreadable = new LycaonApiError("later", 503, "source_unavailable");
      const getWorkerJobWorkspace = vi.fn().mockRejectedValueOnce(unreadable).mockRejectedValueOnce(unreadable).mockResolvedValueOnce(descriptor("inc-1"));
      let workspace!: () => unknown;
      const open = () => createRoot((d) => {
        workspace = createWorkerJobWorkspace(() => ({ getWorkerJobWorkspace }), () => "session-1", () => ownFolder);
        return d;
      });
      const dispose = open();
      flush();
      await vi.advanceTimersByTimeAsync(10_000);
      flush();
      expect(workspace()).toEqual({ workspaceKey: "key-1", expectedIncarnation: "inc-1" });
      dispose();

      getWorkerJobWorkspace.mockReset().mockRejectedValue(unreadable);
      const close = open();
      flush();
      await vi.advanceTimersByTimeAsync(0);
      close();
      const asked = getWorkerJobWorkspace.mock.calls.length;
      await vi.advanceTimersByTimeAsync(300_000);
      expect(getWorkerJobWorkspace).toHaveBeenCalledTimes(asked);
    } finally { vi.useRealTimers(); }
  });

  it("asks again when the family session changes and drops an answer for the old one", async () => {
    let answer: (value: WorkerWorkspaceDescriptor) => void = () => {};
    const getWorkerJobWorkspace = vi.fn(() => new Promise<WorkerWorkspaceDescriptor>((resolve) => { answer = resolve; }));
    const [session, setSession] = createSignal("");
    let workspace!: () => unknown;
    const dispose = createRoot((d) => {
      workspace = createWorkerJobWorkspace(() => ({ getWorkerJobWorkspace }), session, () => ownFolder);
      return d;
    });
    flush();
    expect(getWorkerJobWorkspace).not.toHaveBeenCalled();

    setSession("session-1");
    flush();
    const stale = answer;
    setSession("session-2");
    flush();
    stale(descriptor("old"));
    await Promise.resolve();
    flush();
    expect(workspace()).toBeUndefined();

    answer(descriptor("inc-2"));
    await vi.waitFor(() => { flush(); expect(workspace()).toEqual({ workspaceKey: "key-1", expectedIncarnation: "inc-2" }); });
    expect(getWorkerJobWorkspace.mock.calls.map((call) => call.slice(0, 2))).toEqual([["session-1", "job-1"], ["session-2", "job-1"]]);
    dispose();
  });

  it("names no workspace without a host", () => {
    let workspace!: () => unknown;
    const dispose = createRoot((d) => {
      workspace = createWorkerJobWorkspace(() => null, () => "session-1", () => ownFolder);
      return d;
    });
    flush();
    expect(workspace()).toBeUndefined();
    dispose();
  });
});
