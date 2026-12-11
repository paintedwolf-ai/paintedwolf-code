import { describe, expect, it } from "vitest";
import type { WorkerTask } from "../../api/types.ts";
import {
  collapseWorkersByIdentity,
  findSessionWorker,
  matchesWorkerIdentity,
  workerHistorySubject,
  workerJobRef,
  type WorkerIdentityRefs,
} from "./worker-identity.ts";

function taskRow(overrides: Partial<WorkerTask> & Pick<WorkerTask, "id">): WorkerTask {
  return {
    label: "implementer",
    agent_type: "implementer",
    status: "complete",
    created_at: "2026-11-15T01:00:00Z",
    ...overrides,
  };
}

describe("worker-identity", () => {
  it("collapses multiple round jobs onto the latest round while preserving lifetime counters and brief", () => {
    const round1 = taskRow({
      label: "auth-impl",
      id: "job-r1",
      worker_record_id: "rec-1",
      worker_name: "auth-impl",
      round: 1,
      child_session_id: "child-1",
      parent_session_id: "sess-1",
      project_id: "proj-1",
      brief: "Implement token refresh",
      tool_loops_used: 7,
      tool_calls_used: 18,
      result_handle: "res-1",
      result_disposition: "landed",
      created_at: "2026-11-15T01:00:00Z",
    });
    const round2 = taskRow({
      label: "Worker",
      id: "job-r2",
      worker_record_id: "rec-1",
      round: 2,
      status: "running",
      tool_loops_used: 3,
      tool_calls_used: 22,
      created_at: "2026-11-15T01:05:00Z",
    });
    const other = taskRow({
      label: "scout",
      id: "job-scout",
      worker_record_id: "rec-2",
      worker_name: "scout",
      round: 1,
      parent_session_id: "sess-1",
      brief: "Inspect auth handlers",
      created_at: "2026-11-15T01:02:00Z",
    });

    const collapsed = collapseWorkersByIdentity([round1, other, round2]);
    expect(collapsed).toHaveLength(2);
    expect(collapsed[0]).toMatchObject({
      id: "job-r2",
      worker_record_id: "rec-1",
      worker_name: "auth-impl",
      child_session_id: "child-1",
      parent_session_id: "sess-1",
      project_id: "proj-1",
      round: 2,
      status: "running",
      brief: "Implement token refresh",
      tool_loops_used: 7,
      tool_calls_used: 22,
    });
    expect(collapsed[1]?.id).toBe("job-scout");
  });

  it("falls back to job ID when worker_record_id is absent", () => {
    const first = taskRow({
      label: "builder",
      id: "job-a",
      child_session_id: "child-shared",
      worker_name: "builder",
      parent_session_id: "sess-1",
      created_at: "2026-11-15T01:00:00Z",
    });
    const second = taskRow({
      label: "builder",
      id: "job-b",
      child_session_id: "child-shared",
      worker_name: "builder",
      parent_session_id: "sess-1",
      created_at: "2026-11-15T01:01:00Z",
    });

    const collapsed = collapseWorkersByIdentity([first, second]);
    expect(collapsed.map((w) => w.id)).toEqual(["job-a", "job-b"]);
  });

  it("resolves canonical workers and round job sets from earlier round job ids", () => {
    const round1 = taskRow({
      id: "job-1",
      worker_record_id: "rec-9",
      worker_name: "reviewer",
      child_session_id: "child-9",
      round: 1,
    });
    const round2 = taskRow({
      id: "job-2",
      worker_record_id: "rec-9",
      worker_name: "reviewer",
      child_session_id: "child-9",
      round: 2,
    });
    const sessionList = collapseWorkersByIdentity([round1, round2]);

    expect(findSessionWorker(sessionList, workerJobRef(""))).toBeUndefined();
    expect(findSessionWorker(sessionList, workerJobRef("job-2"))?.id).toBe("job-2");
    expect(findSessionWorker(sessionList, workerJobRef("job-1"), [round1, round2])?.id).toBe("job-2");
    expect(findSessionWorker(sessionList, workerJobRef("unknown"), [round1, round2])).toBeUndefined();
  });

  type RefKind = keyof WorkerIdentityRefs;
  type WorkerField = "id" | "worker_record_id" | "child_session_id" | "worker_name";
  const refKinds: RefKind[] = ["jobIds", "recordIds", "childSessionIds"];
  const fieldOfKind: Record<RefKind, WorkerField> = {
    jobIds: "id",
    recordIds: "worker_record_id",
    childSessionIds: "child_session_id",
  };
  const workerFields: WorkerField[] = ["id", "worker_record_id", "child_session_id", "worker_name"];

  function workerWith(field: WorkerField, value: string): WorkerTask {
    const row = taskRow({
      id: "own-job",
      worker_record_id: "own-record",
      child_session_id: "own-child",
      worker_name: "own-name",
    });
    return { ...row, [field]: value };
  }

  it("compares each reference kind only with the worker field of the same kind", () => {
    for (const kind of refKinds) {
      for (const field of workerFields) {
        const refs: WorkerIdentityRefs = { [kind]: new Set(["target"]) };
        expect(matchesWorkerIdentity(workerWith(field, "target"), refs), `${kind} vs ${field}`).toBe(
          fieldOfKind[kind] === field,
        );
      }
    }
  });

  it("prefers a job match over a record match over a child-session match in any list order", () => {
    const refs: WorkerIdentityRefs = {
      jobIds: new Set(["shared"]),
      recordIds: new Set(["shared"]),
      childSessionIds: new Set(["shared"]),
    };
    const byField = workerFields
      .filter((field) => field !== "worker_name")
      .map((field) => ({ field, row: { ...workerWith(field, "shared"), id: field === "id" ? "shared" : `job-${field}` } }));
    const orders = [
      [0, 1, 2], [0, 2, 1], [1, 0, 2], [1, 2, 0], [2, 0, 1], [2, 1, 0],
    ];
    for (const order of orders) {
      const list = order.map((i) => byField[i]!.row);
      expect(findSessionWorker(list, refs)?.id).toBe("shared");
      const withoutJob = list.filter((row) => row.id !== "shared");
      expect(findSessionWorker(withoutJob, refs)?.id).toBe("job-worker_record_id");
    }
  });

  it("never resolves a worker whose name equals another worker's ID", () => {
    for (const kind of refKinds) {
      const target = `${kind}-value`;
      const named = taskRow({ id: "named-job", worker_record_id: "named-rec", worker_name: target });
      const owner = { ...taskRow({ id: "owner-job", worker_record_id: "owner-rec" }), [fieldOfKind[kind]]: target };
      const refs: WorkerIdentityRefs = { [kind]: new Set([target]) };
      expect(findSessionWorker([named, owner], refs)?.id).toBe(owner.id);
      expect(findSessionWorker([named], refs)).toBeUndefined();
      expect(findSessionWorker([named], refs, [named])).toBeUndefined();
    }
  });

  it("requests History by the worker record, else by the job", () => {
    expect(workerHistorySubject(taskRow({ id: "job-1", worker_record_id: "rec-1", worker_name: "job-2" }))).toBe("rec-1");
    expect(workerHistorySubject(taskRow({ id: "job-1", worker_name: "rec-1" }))).toBe("job-1");
  });
});
