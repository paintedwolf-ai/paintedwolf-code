// @vitest-environment jsdom
import { createEffect, createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import type { WorkerWorkspaceDescriptor, WorkerWorkspaceRoot } from "../../api/types.ts";
import { WORKER_WORKSPACE_STATE } from "../../api/vocab.generated.ts";
import {
  clearWorkerWorkspacesForTests,
  recordWorkerWorkspaces,
  workerWorkspacesForProject,
} from "./worker-workspaces.ts";

function makeDescriptor(roots: WorkerWorkspaceRoot[]): WorkerWorkspaceDescriptor {
  return {
    workspace_key: "ws-1",
    label: "Worker A",
    preparation: 1,
    binding_job_id: "job-1",
    worker_name: "worker-a",
    state: WORKER_WORKSPACE_STATE.READY,
    incarnation: "inc-1",
    roots,
    change_summary: { changed: 1, deleted: 0 },
  };
}

describe("recordWorkerWorkspaces", () => {
  afterEach(() => {
    clearWorkerWorkspacesForTests();
  });

  it("notifies when shown root fields change at the same root count and stays quiet on equal data", () => {
    const projectId = "proj-roots-equality-test";
    let notifications = 0;
    let latest: WorkerWorkspaceDescriptor[] = [];

    const dispose = createRoot((stop) => {
      createEffect(
        () => workerWorkspacesForProject(projectId),
        (next) => {
          notifications++;
          latest = next;
        },
      );
      return stop;
    });

    try {
      flush();
      const baseRoot: WorkerWorkspaceRoot = {
        captured_root_id: "root-1",
        label: "app",
        is_primary: true,
        display_prefix: "",
      };

      recordWorkerWorkspaces(projectId, [makeDescriptor([{ ...baseRoot }])]);
      flush();
      const afterInitial = notifications;
      expect(latest[0]?.roots[0]).toEqual(baseRoot);

      // Equal data in fresh objects must not trigger an extra notification.
      recordWorkerWorkspaces(projectId, [makeDescriptor([{ ...baseRoot }])]);
      flush();
      expect(notifications).toBe(afterInitial);

      // Changing each shown root field at the same root count must notify.
      const variants: WorkerWorkspaceRoot[] = [
        { ...baseRoot, label: "api" },
        { ...baseRoot, label: "api", captured_root_id: "root-2" },
        { ...baseRoot, label: "api", captured_root_id: "root-2", is_primary: false },
        { ...baseRoot, label: "api", captured_root_id: "root-2", is_primary: false, display_prefix: "@api/" },
      ];
      let expectedCount = afterInitial;
      for (const variant of variants) {
        recordWorkerWorkspaces(projectId, [makeDescriptor([variant])]);
        flush();
        expectedCount++;
        expect(notifications).toBe(expectedCount);
        expect(latest[0]?.roots[0]).toEqual(variant);
      }
    } finally {
      dispose();
    }
  });
});
