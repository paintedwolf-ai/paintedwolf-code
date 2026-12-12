import { describe, expect, it, vi } from "vitest";
import { createRoot, createSignal, flush } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import type { WorkerWorkspaceDescriptor } from "../../api/types.ts";
import { createWorkerJobWorkspace, loadWorkerJobWorkspace } from "./worker-job-workspace.ts";

const descriptor = (incarnation?: string): WorkerWorkspaceDescriptor => ({
  workspace_key: "key-1", label: "worker-1", binding_job_id: "job-1", state: "ready", roots: [],
  ...(incarnation ? { incarnation } : {}),
});

describe("loadWorkerJobWorkspace", () => {
  it("selects the host's workspace and incarnation for the job", async () => {
    for (const incarnation of ["inc-1", undefined]) {
      const getWorkerJobWorkspace = vi.fn().mockResolvedValue(descriptor(incarnation));
      const signal = new AbortController().signal;
      await expect(loadWorkerJobWorkspace({ getWorkerJobWorkspace }, "session-1", "job-1", signal))
        .resolves.toEqual(incarnation ? { workspaceKey: "key-1", expectedIncarnation: incarnation } : { workspaceKey: "key-1" });
      expect(getWorkerJobWorkspace).toHaveBeenCalledWith("session-1", "job-1", signal);
    }
  });

  it("names no workspace when the host refuses, so the job's links refuse as reads do", async () => {
    const getWorkerJobWorkspace = vi.fn().mockRejectedValue(new LycaonApiError("none", 404, "worker_workspace_not_found"));
    await expect(loadWorkerJobWorkspace({ getWorkerJobWorkspace }, "session-1", "job-1")).resolves.toBeUndefined();
  });
});

describe("createWorkerJobWorkspace", () => {
  it("asks again when the family session changes and drops an answer for the old one", async () => {
    let answer: (value: WorkerWorkspaceDescriptor) => void = () => {};
    const getWorkerJobWorkspace = vi.fn(() => new Promise<WorkerWorkspaceDescriptor>((resolve) => { answer = resolve; }));
    const [session, setSession] = createSignal("");
    let workspace!: () => unknown;
    const dispose = createRoot((d) => {
      workspace = createWorkerJobWorkspace(() => ({ getWorkerJobWorkspace }), session, "job-1");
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
      workspace = createWorkerJobWorkspace(() => null, () => "session-1", "job-1");
      return d;
    });
    flush();
    expect(workspace()).toBeUndefined();
    dispose();
  });
});
