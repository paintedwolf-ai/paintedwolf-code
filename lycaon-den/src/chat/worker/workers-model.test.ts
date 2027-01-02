import { findingAgentLabel } from "./worker-coordination-model.ts";
import { describe, expect, it } from "vitest";
import type { WorkerTask } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { sessionWorkers } from "../actions/chat-actions.ts";
import {
  canCancelWorker,
  reconcileWorkerFromListRefresh,
  reconcileSessionWorkersFromList,
  dedupeWorkersById,
  normalizeWorkerEvent,
  sortWorkerTasks,
  syncWorkerFromTaskToolMessage,
  taskDispatchCallForWorker,
  workerDispatchParamRows,
  workerRowTitle,
  workerRowTitleDisambiguated,
  workersForSession,
  summaryRowStatus,
  workerRowStatus,
  workerDependencyCounts,
  workerDependencyLabel,
  workerRowAgentHeading,
  workerStoreFingerprint,
  workerTasksSliceEqual,
  sessionWorkerRows,
} from "./workers-model.ts";
import { allWorkerStatuses, allWorkerSummaryStatuses } from "../../api/enum-registries.ts";

function worker(
  id: string,
  status: WorkerTask["status"],
  createdAt = "2026-01-01T00:00:00Z",
): WorkerTask {
  return {
    label: "implementer",
    id,
    parent_session_id: "sess-1",
    agent_type: "implementer",
    status,
    created_at: createdAt,
  };
}

describe("workers-model", () => {
  it("summarizes waiting dependencies and makes readiness part of row identity", () => {
    const pending = { ...worker("consumer", "pending"), dependencies: [{ worker_id: "p", state: "waiting" as const }] };
    const blocked = { ...pending, dependencies: [{ worker_id: "p", state: "blocked" as const }] };
    const damaged = { ...pending, dependencies: [{ worker_id: "d", state: "unreadable" as const }] };
    const mixed = { ...pending, dependencies: [
      ...damaged.dependencies, ...pending.dependencies, { worker_id: "b", state: "blocked" as const },
      { worker_id: "r", state: "ready" as const }, { worker_id: "e", state: "unreadable" as const },
    ] };
    expect(new Set([pending, blocked, damaged].map(workerStoreFingerprint)).size).toBe(3);
    expect(workerDependencyLabel(damaged)).toBeDefined();
    expect(workerDependencyCounts(mixed)).toEqual({ unreadable: 2, blocked: 1, waiting: 1, ready: 1 });
    expect(workerDependencyLabel(mixed)).not.toBe(workerDependencyLabel(damaged));
    expect(workerDependencyLabel({ ...pending, dependencies: [{ worker_id: "p", state: "ready" }] })).toBeUndefined();
    expect(workerDependencyLabel({ ...pending, status: "canceled" })).toBeUndefined();
  });
  it.each([
    ["pending", true], ["running", true], ["waiting", true], ["held", true],
    ["complete", false], ["failed", false], ["canceled", false],
  ] as const)("offers cancellation for %s exactly while the job is active", (status, expected) => {
    expect(canCancelWorker(worker("job", status))).toBe(expected);
  });

  it("dedupes workers by job id", () => {
    const rows = dedupeWorkersById([
      worker("job-1", "running", "2026-01-01T00:00:00Z"),
      worker("job-1", "complete", "2026-01-02T00:00:00Z"),
      worker("job-2", "pending"),
    ]);
    expect(rows.map((w) => w.id).sort()).toEqual(["job-1", "job-2"]);
    expect(rows.find((w) => w.id === "job-1")?.status).toBe("complete");
  });

  it("workerTasksSliceEqual ignores object identity when fingerprints match", () => {
    const row = worker("job-1", "running");
    expect(workerStoreFingerprint(row)).toBe(workerStoreFingerprint({ ...row }));
    expect(workerTasksSliceEqual([row], [{ ...row }])).toBe(true);
    expect(
      workerTasksSliceEqual([row], [{ ...row, status: "complete" }]),
    ).toBe(false);
    expect(
      workerTasksSliceEqual(
        [{ ...row, tool_loops_used: 1 }],
        [{ ...row, tool_loops_used: 2 }],
      ),
    ).toBe(false);
    expect(
      workerStoreFingerprint({ ...row, brief: "a" }) ===
        workerStoreFingerprint({ ...row, brief: "b" }),
    ).toBe(false);
    expect(
      workerStoreFingerprint({
        ...row,
        context_usage: { prompt_tokens: 1, window: 100 },
      }) ===
        workerStoreFingerprint({
          ...row,
          context_usage: { prompt_tokens: 1, window: 200 },
        }),
    ).toBe(false);
  });

  it("reconcileWorkerFromListRefresh keeps higher live tool_loops_used", () => {
    const existing: WorkerTask = {
      ...worker("job-1", "running"),
      tool_loops_used: 12,
      context_usage: {
        prompt_tokens: 8000,
        window: 128000,
        compaction_threshold: 100000,
      },
    };
    const incoming: WorkerTask = {
      ...existing,
      tool_loops_used: 0,
      context_usage: undefined,
    };
    const merged = reconcileWorkerFromListRefresh(existing, incoming);
    expect(merged.tool_loops_used).toBe(12);
    expect(merged.context_usage?.prompt_tokens).toBe(8000);
  });

  it("reconcileSessionWorkersFromList merges per job id", () => {
    const existing = [
      {
        ...worker("job-1", "running"),
        tool_loops_used: 7,
      },
    ];
    const incoming = [
      {
        ...worker("job-1", "running"),
      },
    ];
    expect(reconcileSessionWorkersFromList(existing, incoming)[0]?.tool_loops_used).toBe(
      7,
    );
  });

  it("uses the persisted brief for drawer titles", () => {
    expect(
      workerRowTitle({
        ...worker("job-1", "complete"),
        brief: "Verify the upgraded /path/index.html more thoroughly.",
      }),
    ).toBe("Verify the upgraded /path/index.html more thoroughly.");
  });

  it("uses the agent label when brief is absent", () => {
    expect(
      workerRowTitle({
        ...worker("job-1", "complete"),
      }),
    ).toBe("implementer");
  });

  it("uses the wire label for the same worker across roster and peer views", () => {
    const row = { ...worker("job", "running"), label: "Audit team", worker_name: "audit", agent_type: "reviewer" };
    expect(workerRowTitle(row)).toBe(row.label);
    expect(workerRowAgentHeading(row)).toBe(row.label);
    expect(findingAgentLabel([row], row.id)).toBe(row.label);
    expect(workerRowAgentHeading({ ...row, parent_worker_name: "parent" })).toBe("Audit team · started by parent");
  });

  it("disambiguates duplicate drawer titles", () => {
    const peers = [
      { ...worker("job-aaaa-bbbb-cccc", "running"), label: "first builder", brief: "Build game" },
      { ...worker("job-dddd-eeee-ffff", "complete"), brief: "Build game" },
    ];
    expect(workerRowTitleDisambiguated(peers[0]!, peers)).toBe("Build game · first builder");
  });

  it("maps complete job with partial result to partial row status", () => {
    expect(
      workerRowStatus({
        ...worker("job-p", "complete"),
        result: { status: "partial", summary: "no disk proof" },
      }),
    ).toBe("partial");
  });

  it("maps merged branch to done even when result status is partial", () => {
    expect(
      workerRowStatus({
        ...worker("job-m", "complete"),
        merge_status: "merged",
        result: { status: "partial", summary: "survey only" },
      }),
    ).toBe("done");
  });

  it("maps orphaned overlay to partial row status", () => {
    // An orphaned overlay (parent was rejected) landed nothing on primary
    // and needs coordinator action — rebase onto primary, reject, or recreate.
    expect(
      workerRowStatus({
        ...worker("job-s", "complete"),
        merge_status: "orphaned",
      }),
    ).toBe("partial");
  });

  it("maps rejected overlay to done row status", () => {
    expect(
      workerRowStatus({
        ...worker("job-r", "complete"),
        merge_status: "rejected",
      }),
    ).toBe("done");
  });

  it("maps rebasing overlay to open row status", () => {
    expect(
      workerRowStatus({
        ...worker("job-rb", "complete"),
        merge_status: "rebasing",
      }),
    ).toBe("open");
  });

  it("maps complete branch pending promote to open row status", () => {
    expect(
      workerRowStatus({
        ...worker("job-m", "complete"),
        merge_status: "pending",
      }),
    ).toBe("open");
  });

  it("maps worker_summary open status from result", () => {
    expect(
      workerRowStatus({
        ...worker("job-u", "complete"),
        result: { status: "open", summary: "Created game.py" },
      }),
    ).toBe("open");
  });

  it("names a row status for every declared status and keeps an unknown one unknown", () => {
    for (const status of allWorkerSummaryStatuses()) {
      expect(summaryRowStatus(status)).not.toBe("unknown");
    }
    expect(summaryRowStatus(undefined)).toBeUndefined();
    expect(summaryRowStatus("future_status")).toBe("unknown");
    for (const status of allWorkerStatuses()) {
      expect(workerRowStatus(worker(`job-${status}`, status))).not.toBe("unknown");
    }
    expect(workerRowStatus(worker("job-future", "future_status" as WorkerTask["status"]))).toBe("unknown");
  });

  it("lets a completed job's declared result outrank the overlay", () => {
    for (const status of allWorkerSummaryStatuses()) {
      const declared = summaryRowStatus(status);
      const row = workerRowStatus({ ...worker(`job-${status}`, "complete"), merge_status: "pending", result: { status, summary: "s" } });
      expect(row).toBe(declared === "done" ? "open" : declared);
    }
  });

  it("sorts running workers before completed", () => {
    const sorted = sortWorkerTasks([
      worker("done", "complete"),
      worker("run", "running"),
    ]);
    expect(sorted[0]?.id).toBe("run");
    expect(workerRowStatus(sorted[0]!)).toBe("running");
    expect(workerRowStatus(sorted[1]!)).toBe("done");
  });

  it("workersForSession filters by parent_session_id", () => {
    const rows = workersForSession(
      [
        worker("a", "running"),
        { ...worker("b", "pending"), parent_session_id: "other" },
      ],
      "sess-1",
    );
    expect(rows.map((w) => w.id)).toEqual(["a"]);
  });


  it("syncWorkerFromTaskToolMessage upserts roster row from task tool result", () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "busy",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.installTranscriptBaseline(
      "sess-1",
      [
        {
          id: "a1",
          role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
          content: "",
          tool_calls: [
            {
              id: "tc1",
              name: "task",
              args: {
                agent_type: "path-explorer",
                brief: { goal: "Map src/ layout", done_when: ["Return results."] },
                scope: { mode: "read", paths: ["src/"] },
              },
            },
          ],
          created_at: "t",
        },
        {
          id: "t1",
          role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
          content:
            '{"job_id":"job-1","child_session_id":"child-1","agent_type":"path-explorer","status":"enqueued"}',
          tool_result: {
            content:
              '{"job_id":"job-1","child_session_id":"child-1","agent_type":"path-explorer","status":"enqueued"}',
            dispatch: { worker_id: "job-1", child_session_id: "child-1", agent_type: "path-explorer", label: "Path explorer" },
            tool: "task",
            tool_call_id: "tc1",
            assistant_message_id: "a1",
            tool_args: {
              agent_type: "path-explorer",
              brief: { goal: "Map src/ layout", done_when: ["Return results."] },
              scope: { mode: "read", paths: ["src/"] },
            },
          },
          created_at: "t",
        },
      ],
      0,
    );
    syncWorkerFromTaskToolMessage(store, "sess-1", store.state.messages[1]!);
    expect(store.state.workers[0]).toMatchObject({
      id: "job-1",
      parent_session_id: "sess-1",
      child_session_id: "child-1",
      brief: "Map src/ layout",
    });
    expect(sessionWorkers(store, "sess-1")).toHaveLength(1);
  });

  it("resolves the parent dispatch params", () => {
    const row = {
      ...worker("job-1", "running"),
      agent_type: "implementer",
      brief: "## Goal\nAdd tests",
    };
    const messages = [
      {
        id: "a1",
        role: "assistant" as const, origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
        content: "",
        tool_calls: [
          {
            id: "tc1",
            name: "task",
            args: {
              name: "reviewer",
              agent_type: "implementer",
              brief: { goal: "## Goal\nAdd tests", done_when: ["Return results."] },
              files: ["src/foo.ts"],
              scope: { mode: "write", paths: ["src/foo.ts"] },
            },
          },
        ],
        created_at: "t",
      },
      {
        id: "t1",
        role: "tool" as const, origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
        content: '{"job_id":"job-1","status":"enqueued"}',
        tool_result: {
          content: '{"job_id":"job-1","status":"enqueued"}',
          dispatch: { worker_id: "job-1", child_session_id: "child-1", agent_type: "implementer" },
          tool: "task",
          tool_call_id: "tc1",
          assistant_message_id: "a1",
          tool_args: {
            name: "reviewer",
            agent_type: "implementer",
            brief: { goal: "## Goal\nAdd tests", done_when: ["Return results."] },
            files: ["src/foo.ts"],
            scope: { mode: "write", paths: ["src/foo.ts"] },
          },
        },
        created_at: "t",
      },
    ];
    const otherRound = { ...worker("job-2", "running"), worker_name: "reviewer" };
    expect(taskDispatchCallForWorker(messages, otherRound.id, otherRound)).toBeNull();
    expect(taskDispatchCallForWorker(messages, otherRound.id, {
      ...otherRound, child_session_id: "child-1",
    })?.tool).toBe("task");
    expect(workerDispatchParamRows(row, messages)).toEqual([
      { label: "Name", value: "reviewer" },
      { label: "Agent", value: "implementer" },
      { label: "Scope", value: "write · focus: src/foo.ts" },
      { label: "Files", value: "src/foo.ts" },
    ]);
  });

  it("resolves worker detail rows from stored start calls and not from a command that started a round", () => {
    const makeDispatchToolMessage = (opts: {
      tool: string;
      workerId: string;
      childSessionId: string;
      name: string;
      agentType: string;
      file: string;
      assistantMessageId?: string;
      toolCallId?: string;
    }) => ({
      id: `msg-${opts.tool}-${opts.workerId}`,
      role: "tool" as const,
      origin: "tool" as const,
      authority: "none" as const,
      trust_tier: "untrusted" as const,
      content: JSON.stringify({ job_id: opts.workerId, status: "enqueued" }),
      tool_result: {
        content: JSON.stringify({ job_id: opts.workerId, status: "enqueued" }),
        dispatch: {
          worker_id: opts.workerId,
          child_session_id: opts.childSessionId,
          agent_type: opts.agentType,
        },
        tool: opts.tool,
        tool_call_id: opts.toolCallId ?? `tc-${opts.workerId}`,
        assistant_message_id: opts.assistantMessageId ?? `a-${opts.workerId}`,
        tool_args: {
          name: opts.name,
          agent_type: opts.agentType,
          brief: { goal: "Inspect dispatch alias", done_when: ["Return rows."] },
          files: [opts.file],
          scope: { mode: "write", paths: [opts.file] },
        },
      },
      created_at: "t",
    });

    const messages = [
      makeDispatchToolMessage({
        tool: "task",
        workerId: "job-active",
        childSessionId: "child-active",
        name: "alpha-worker",
        agentType: "implementer",
        file: "src/active.ts",
      }),
      makeDispatchToolMessage({
        tool: "delegate_dispatch",
        workerId: "job-legacy",
        childSessionId: "child-legacy",
        name: "legacy-worker",
        agentType: "reviewer",
        file: "src/legacy.ts",
      }),
      {
        id: "msg-rows",
        role: "tool" as const,
        origin: "tool" as const,
        authority: "none" as const,
        trust_tier: "untrusted" as const,
        content: "ok",
        tool_result: {
          content: "ok",
          tool: "command",
          tool_call_id: "tc-rows",
          assistant_message_id: "a-rows",
          tool_args: { command: 'sqlite3 "$db/records.db" "INSERT INTO …"' },
          worker_starts: [{ worker_id: "job-unrelated", child_session_id: "child-unrelated", agent_type: "implementer" }],
        },
        created_at: "t",
      },
      makeDispatchToolMessage({
        tool: "delegate_dispatch",
        workerId: "job-missing-id",
        childSessionId: "child-missing-id",
        name: "orphan-worker",
        agentType: "implementer",
        file: "src/orphan.ts",
        assistantMessageId: "",
      }),
    ];

    const activeRow = { ...worker("job-active", "running"), child_session_id: "child-active" };
    const legacyRow = { ...worker("job-legacy", "running"), child_session_id: "child-legacy" };
    const unrelatedRow = { ...worker("job-unrelated", "running"), child_session_id: "child-unrelated" };
    const missingIdRow = { ...worker("job-missing-id", "running"), child_session_id: "child-missing-id" };

    expect(taskDispatchCallForWorker(messages, activeRow.id, activeRow)?.tool).toBe("task");
    expect(workerDispatchParamRows(activeRow, messages)).toEqual([
      { label: "Name", value: "alpha-worker" },
      { label: "Agent", value: "implementer" },
      { label: "Scope", value: "write · focus: src/active.ts" },
      { label: "Files", value: "src/active.ts" },
    ]);

    expect(taskDispatchCallForWorker(messages, legacyRow.id, legacyRow)?.tool).toBe("delegate_dispatch");
    expect(workerDispatchParamRows(legacyRow, messages)).toEqual([
      { label: "Name", value: "legacy-worker" },
      { label: "Agent", value: "reviewer" },
      { label: "Scope", value: "write · focus: src/legacy.ts" },
      { label: "Files", value: "src/legacy.ts" },
    ]);

    expect(taskDispatchCallForWorker(messages, unrelatedRow.id, unrelatedRow)).toBeNull();
    expect(workerDispatchParamRows(unrelatedRow, messages)).toEqual([]);
    expect(workerDispatchParamRows(missingIdRow, messages)).toEqual([]);

    const otherJob = worker("job-other", "running");
    expect(taskDispatchCallForWorker(messages, otherJob.id, otherJob)).toBeNull();
    expect(taskDispatchCallForWorker(messages, otherJob.id, { ...otherJob, child_session_id: "child-legacy" })?.tool)
      .toBe("delegate_dispatch");
    expect(taskDispatchCallForWorker(messages, otherJob.id, { ...otherJob, child_session_id: "child-active" })?.tool)
      .toBe("task");
    expect(taskDispatchCallForWorker(messages, otherJob.id, { ...otherJob, child_session_id: "child-unrelated" }))
      .toBeNull();
  });

  it("keeps the stored start call when a later command gives the same child another round", () => {
    const makeResult = (opts: {
      id: string;
      tool: string;
      workerId: string;
      childSessionId: string;
      args: Record<string, unknown>;
    }) => ({
      id: opts.id,
      role: "tool" as const,
      origin: "tool" as const,
      authority: "none" as const,
      trust_tier: "untrusted" as const,
      content: JSON.stringify({ job_id: opts.workerId, status: "enqueued" }),
      tool_result: {
        content: JSON.stringify({ job_id: opts.workerId, status: "enqueued" }),
        dispatch: {
          worker_id: opts.workerId,
          child_session_id: opts.childSessionId,
          agent_type: "implementer",
        },
        tool: opts.tool,
        tool_call_id: `tc-${opts.id}`,
        assistant_message_id: `a-${opts.id}`,
        tool_args: opts.args,
      },
      created_at: "t",
    });

    for (const initialTool of ["task", "delegate_dispatch"] as const) {
      const messages = [
        makeResult({
          id: `${initialTool}-1`,
          tool: initialTool,
          workerId: "job-initial",
          childSessionId: "child-shared",
          args: {
            name: "builder",
            agent_type: "implementer",
            brief: { goal: "Initial task", done_when: ["Done."] },
            files: ["src/initial.ts"],
            scope: { mode: "write", paths: ["src/initial.ts"] },
          },
        }),
        {
          id: `${initialTool}-rows-2`,
          role: "tool" as const,
          origin: "tool" as const,
          authority: "none" as const,
          trust_tier: "untrusted" as const,
          content: "ok",
          tool_result: {
            content: "ok",
            tool: "command",
            tool_call_id: "tc-rows-2",
            assistant_message_id: "a-rows-2",
            tool_args: { command: 'sqlite3 "$db/records.db" "INSERT INTO …"' },
            worker_starts: [{ worker_id: "job-followup", child_session_id: "child-shared", agent_type: "implementer" }],
          },
          created_at: "t",
        },
      ];

      const followupWorker = {
        ...worker("job-followup", "running"),
        child_session_id: "child-shared",
      };
      // Lookup for the later job_id must fall back via child_session_id to the initial task,
      // not match the command that started the later round.
      expect(taskDispatchCallForWorker(messages, followupWorker.id, followupWorker)?.tool).toBe(initialTool);
      expect(workerDispatchParamRows(followupWorker, messages)).toEqual([
        { label: "Name", value: "builder" },
        { label: "Agent", value: "implementer" },
        { label: "Scope", value: "write · focus: src/initial.ts" },
        { label: "Files", value: "src/initial.ts" },
      ]);
    }
  });

  it("keeps the worker history address across event-first and transcript-first delivery", () => {
    const scope = { kind: "session", project_id: "proj-1", session_id: "sess-1" } as const;
    const event = { label: "implementer", worker_id: "job-1", status: "running", worker_record_id: "rec-1" } as const;
    for (const seeded of [false, true]) {
      const store = createAppStore();
      const dispatch = { ...event, parent_session_id: scope.session_id };
      if (seeded) store.actions.updateWorker(dispatch);
      store.actions.updateWorker(normalizeWorkerEvent(event, scope));
      store.actions.updateWorker({ ...dispatch, status: "complete" });
      expect(sessionWorkers(store, scope.session_id)).toMatchObject([{
        id: event.worker_id, worker_record_id: "rec-1", project_id: scope.project_id,
        parent_session_id: scope.session_id, status: "complete",
      }]);
    }
    expect(normalizeWorkerEvent(event, { kind: "project", project_id: "proj-1" }).parent_session_id).toBeUndefined();
  });

  it("includes nested grandchild workers in the session family and formats their heading", () => {
    const child: WorkerTask = {
      ...worker("job-child", "running", "2026-01-01T00:01:00Z"),
      parent_session_id: "sess-1",
      child_session_id: "child-1",
      worker_name: "audit",
    };
    const grandchild: WorkerTask = {
      ...worker("job-grandchild", "running", "2026-01-01T00:02:00Z"),
      parent_session_id: "child-1",
      child_session_id: "grandchild-1",
      worker_name: "sub-audit",
      label: "sub-audit",
      parent_worker_name: "audit",
    };
    const unrelated: WorkerTask = {
      ...worker("job-other", "running", "2026-01-01T00:03:00Z"),
      parent_session_id: "sess-other",
      child_session_id: "other-child-1",
    };
    const unrelatedNested: WorkerTask = {
      ...worker("job-other-nested", "running", "2026-01-01T00:04:00Z"),
      parent_session_id: "other-child-1",
      child_session_id: "other-grandchild-1",
      worker_name: "other-sub",
      parent_worker_name: "other-audit",
    };
    const missingParent: WorkerTask = {
      ...worker("job-missing-parent", "running", "2026-01-01T00:05:00Z"),
      parent_session_id: undefined,
    };
    const family = workersForSession(
      [child, grandchild, unrelated, unrelatedNested, missingParent],
      "sess-1",
    );
    expect(family.map((w) => w.id)).toEqual(["job-child", "job-grandchild"]);
    expect(workerRowAgentHeading(grandchild)).toBe("sub-audit · started by audit");
  });

  it("sessionWorkerRows lists failed and canceled real jobs in normal mode", () => {
    const rows = [
      worker("job-run", "running", "2026-01-01T00:03:00Z"),
      worker("job-done", "complete", "2026-01-01T00:02:00Z"),
      worker("job-fail", "failed", "2026-01-01T00:01:00Z"),
      worker("job-cancel", "canceled", "2026-01-01T00:00:00Z"),
    ];
    expect(sessionWorkerRows(rows).map((w) => w.id)).toEqual([
      "job-run",
      "job-done",
      "job-fail",
      "job-cancel",
    ]);
  });

  const fingerprintBase: WorkerTask = {
    ...worker("job-fp", "failed", "2026-01-01T00:00:00Z"),
    failure: {
      code: "provider_error",
      title: "Initial title",
      message: "Same message",
      suggested_action: "Try again",
    },
    result: {
      status: "complete",
      grounding: { traced: true, observed_path_count: 1 },
    },
    workspace_kind: "project",
    scope: { mode: "read" },
  };
  it.each<[string, Partial<WorkerTask>]>([
    ["failure title", { failure: { ...fingerprintBase.failure, title: "Updated title" } }],
    ["suggested_action", { failure: { ...fingerprintBase.failure, suggested_action: "Check API key" } }],
    [
      "result grounding",
      { result: { ...fingerprintBase.result, grounding: { traced: false, observed_path_count: 2 } } },
    ],
    ["workspace_kind", { workspace_kind: "own_folder" }],
    ["scope mode", { scope: { mode: "write" } }],
  ])("workerStoreFingerprint detects a change to %s", (_field, change) => {
    const changed: WorkerTask = { ...fingerprintBase, ...change };
    expect(workerStoreFingerprint(changed)).not.toBe(workerStoreFingerprint(fingerprintBase));
    expect(workerTasksSliceEqual([fingerprintBase], [changed])).toBe(false);
  });
});
