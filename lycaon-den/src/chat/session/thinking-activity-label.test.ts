import { readFileSync } from "node:fs";
import { parse } from "yaml";
import { describe, expect, it, beforeEach } from "vitest";
import type {
  Message,
  ProviderKindTemplate,
  ProviderMeta,
  WorkerTask,
  WorkflowRun,
} from "../../api/types.ts";
import {
  applyBackgroundProcessEvent,
  resetBackgroundProcessStoreForTests,
} from "../tool/background-process-store.ts";
import {
  ACTIVITY_LABEL_WEIGHTS,
  collectThinkingActivityCandidates,
  findLatestRunningToolInTurn,
  formatThinkingLabel,
  resolveThinkingActivityLabel,
  selectThinkingActivityCandidate,
} from "./thinking-activity-label.ts";

function assistantWithTool(
  id: string,
  tool: string,
  args: Record<string, unknown> = {},
): Message {
  return {
    id,
    role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
    content: "",
    created_at: "t",
    tool_calls: [{ id: `${id}-call`, name: tool, args }],
  };
}

function worker(partial: Partial<WorkerTask> & Pick<WorkerTask, "id">): WorkerTask {
  return {
    label: "explore",
    agent_type: "explore",
    status: "running",
    created_at: "2026-01-01T00:00:00Z",
    ...partial,
    brief: partial.brief,
  };
}

describe("thinking-activity-label", () => {
  beforeEach(() => {
    resetBackgroundProcessStoreForTests();
  });

  it("always emits trailing ellipsis in resolved labels", () => {
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "bg-1",
      stream: "stdout",
      text: "working",
      end_offset: 0,
      running: true,
    });
    const samples = [
      resolveThinkingActivityLabel({
        messages: [
          { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
          assistantWithTool("a1", "verify", { command: "./task check-fast" }),
        ],
      }),
      resolveThinkingActivityLabel({
        batchPhase: "integrate",
        workers: [worker({ id: "w1", agent_type: "explore" })],
      }),
      resolveThinkingActivityLabel({
        promptStarting: true,
      }),
      resolveThinkingActivityLabel({
        sessionId: "s1",
      }),
    ];
    for (const label of samples) {
      expect(label.endsWith("...")).toBe(true);
    }
  });

  it("prefers running tool over coordinator surface", () => {
    expect(
      resolveThinkingActivityLabel({
        messages: [
          { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "fix tests", created_at: "t" },
          assistantWithTool("a1", "verify", {
            command: "./task check-fast",
          }),
        ],
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_investigate",
        },
      }),
    ).toBe("Running tests · ./task check-fast...");
  });

  it("labels the host's selected triggers and ignores unadmitted wait arguments", () => {
    const messages = [assistantWithTool("a1", "wait", {
      reason: "parallel scouts finishing survey",
      conditions: [{ kind: "process_done" }],
    })];
    expect(resolveThinkingActivityLabel({ messages })).toBe("Waiting...");
    expect(resolveThinkingActivityLabel({
      messages,
      activities: [{
        activity_id: "host-wait", session_id: "s1", kind: "awaiting_wake", status: "active", role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "t",
        tool_name: "wait", tool_call_id: "a1-call", wait_delivery: "waiting", wait_triggers: ["all_workers_idle"],
      }],
    })).toBe("Waiting for workers...");
    expect(resolveThinkingActivityLabel({
      messages,
      activities: [{
        activity_id: "host-wait", session_id: "s1", kind: "awaiting_wake", status: "active", role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "t",
        tool_name: "wait", tool_call_id: "a1-call", wait_delivery: "waiting", wait_triggers: ["process_done"],
      }],
    })).toBe("Waiting for a command to finish...");
    expect(resolveThinkingActivityLabel({
      messages,
      activities: [{
        activity_id: "host-wait", session_id: "s1", kind: "awaiting_wake", status: "active", role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "t",
        tool_name: "wait", tool_call_id: "a1-call", wait_delivery: "waiting", wait_triggers: ["output_idle"],
      }],
    })).toBe("Waiting for command output to settle...");
  });

  it("projects the host's wait priority regardless of delivery order", () => {
    const path = new URL("../../../../lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml", import.meta.url);
    const { wait_conditions: rows } = parse(readFileSync(path, "utf8")) as {
      wait_conditions: { kind: string; label: string }[];
    };
    expect(rows.length).toBeGreaterThan(0);
    const messages = [assistantWithTool("a1", "wait", {})];
    for (const [index, row] of rows.entries()) {
      const triggers = rows.slice(index).map(({ kind }) => kind);
      for (const wait_triggers of [[row.kind], triggers, [...triggers].reverse()]) {
        expect(resolveThinkingActivityLabel({
          messages,
          activities: [{
            activity_id: "host-wait", session_id: "s1", kind: "awaiting_wake", status: "active", role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "t",
            tool_name: "wait", tool_call_id: "a1-call", wait_delivery: "waiting", wait_triggers,
          }],
        })).toBe(formatThinkingLabel(row.label));
      }
    }
  });

  describe("cut marker vs thinking dots", () => {
    it("ends a whole line in thinking dots", () => {
      expect(formatThinkingLabel("Run tests")).toBe("Run tests...");
    });

    // Preserve an upstream cut marker within the larger display budget.
    it("keeps a cut marker the host already applied", () => {
      const clamped = `${"a".repeat(60)}…`;
      expect(
        resolveThinkingActivityLabel({
          progressSteps: [{ label: clamped, state: "pending" }],
          progressRunning: true,
        }),
      ).toBe(clamped);
    });

    it("does not stack dots on a label that ends in a period", () => {
      expect(formatThinkingLabel("Run tests.")).toBe("Run tests...");
    });

    it("collapses a multi-line value into the one-line lane", () => {
      expect(formatThinkingLabel("first line\n  second line")).toBe(
        "first line second line...",
      );
    });

    it("falls back to Thinking on empty input", () => {
      expect(formatThinkingLabel("   ")).toBe("Thinking...");
    });
  });

  // Structured host activity outranks checklist order.
  it("uses batch phase over the first open progress step", () => {
    expect(
      resolveThinkingActivityLabel({
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_investigate",
        },
        progressSteps: [
          { label: "Run check-fast", state: "pending" },
          { label: "Commit changes", state: "pending" },
        ],
        progressRunning: true,
        batchPhase: "integrate",
      }),
    ).toBe("Combining results...");
  });

  it("uses coordinator surface over the first open progress step", () => {
    expect(
      resolveThinkingActivityLabel({
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_investigate",
          activity_label: "Exploring the project",
        },
        progressSteps: [{ label: "Run check-fast", state: "pending" }],
        progressRunning: true,
      }),
    ).toBe("Exploring the project...");
  });

  it("prefers an open host activity lease over progress", () => {
    expect(
      resolveThinkingActivityLabel({
        activities: [
          {
            activity_id: "activity-1",
            session_id: "s1",
            kind: "preparing_context",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
          },
        ],
        progressSteps: [{ label: "Run check-fast", state: "pending" }],
        progressRunning: true,
      }),
    ).toBe("Preparing context...");
  });

  it.each([
    { status: "active", source: "host_activity", weight: ACTIVITY_LABEL_WEIGHTS.indexingCredentials },
    { status: "done", source: "progress_step", weight: ACTIVITY_LABEL_WEIGHTS.progressStepFirstOpen },
  ] as const)("follows the $status credential-file wait lease", ({ status, source, weight }) => {
    const candidate = selectThinkingActivityCandidate({
      activities: [
        {
          activity_id: "activity-1",
          session_id: "s1",
          kind: "indexing_credentials",
          status,
          role: "coordinator",
          seq: 1,
          epoch: "epoch-1",
          started_at: "2026-01-01T00:00:00Z",
          indexing: { root_id: "r1", root_label: "web-app", directories_visited: 214, credential_files_read: 3 },
        },
      ],
      progressSteps: [{ label: "Run check-fast", state: "pending" }],
      progressRunning: true,
    });

    expect(candidate).toMatchObject({ source, weight });
  });

  it("shows the local decision over the turn's preparing lease", () => {
    expect(
      resolveThinkingActivityLabel({
        activities: [
          {
            activity_id: "activity-1",
            session_id: "s1",
            kind: "preparing_context",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
          },
          {
            activity_id: "activity-2",
            session_id: "s1",
            kind: "deciding",
            status: "active",
            role: "coordinator",
            seq: 2,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:01Z",
            decision_trigger: "turn",
          },
        ],
      }),
    ).toBe("Local AI is deciding what to load...");
  });

  it("labels a decision by what asked it", () => {
    expect(
      resolveThinkingActivityLabel({
        activities: [
          {
            activity_id: "activity-1",
            session_id: "s1",
            kind: "deciding",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
            decision_trigger: "request",
            tool_call_id: "call-1",
          },
        ],
      }),
    ).toBe("Local AI is matching tools...");
  });

  it("labels visibility without attributing a model decision", () => {
    expect(
      resolveThinkingActivityLabel({
        activities: [
          {
            activity_id: "visibility",
            session_id: "s1",
            kind: "deciding",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
            decision_trigger: "visibility",
          },
        ],
      }),
    ).toBe("Updating available tools and skills...");
  });

  it("uses a generic deciding label when decision_trigger is absent or unknown", () => {
    expect(
      resolveThinkingActivityLabel({
        activities: [
          {
            activity_id: "deciding-absent",
            session_id: "s1",
            kind: "deciding",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    ).toBe("Local AI is deciding...");
    expect(
      resolveThinkingActivityLabel({
        activities: [
          {
            activity_id: "deciding-unknown",
            session_id: "s1",
            kind: "deciding",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
            decision_trigger: "future_trigger" as never,
          },
        ],
      }),
    ).toBe("Local AI is deciding...");
  });

  it("labels the workflow-start boot window from its host lease", () => {
    expect(
      resolveThinkingActivityLabel({
        activities: [
          {
            activity_id: "activity-1",
            session_id: "s1",
            kind: "starting_workflow",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
          },
        ],
        progressSteps: [{ label: "Run check-fast", state: "pending" }],
        progressRunning: true,
      }),
    ).toBe("Starting workflow...");
  });

  it("uses the canonical tool call args for an active tool lease", () => {
    expect(
      resolveThinkingActivityLabel({
        messages: [
          { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
          assistantWithTool("a1", "verify", { command: "./task check-fast" }),
        ],
        activities: [
          {
            activity_id: "activity-1",
            session_id: "s1",
            kind: "running_tool",
            status: "active",
            role: "coordinator",
            seq: 1,
            epoch: "epoch-1",
            started_at: "2026-01-01T00:00:00Z",
            tool_name: "verify",
            tool_call_id: "a1-call",
          },
        ],
      }),
    ).toBe("Running tests · ./task check-fast...");
  });

  it("skips checked-off rows when picking the first open one", () => {
    expect(
      resolveThinkingActivityLabel({
        progressSteps: [
          { label: "Map the auth hooks", state: "done" },
          { label: "Wire middleware", state: "pending" },
        ],
        progressRunning: true,
      }),
    ).toBe("Wire middleware...");
  });

  it("renders host-measured search progress", () => {
    const activity = {
      activity_id: "search-1",
      session_id: "s1",
      kind: "running_tool" as const,
      status: "active" as const,
      role: "coordinator" as const,
      seq: 1,
      epoch: "epoch-1",
      started_at: "2026-01-01T00:00:00Z",
      tool_name: "grep",
      progress: { phase: "searching" as const, files_searched: 120, files_skipped: 8, matches: 3 },
    };
    expect(resolveThinkingActivityLabel({ activities: [activity] }))
      .toBe("Searching files · 120 searched · 3 matches · 8 skipped...");
    expect(resolveThinkingActivityLabel({ activities: [{ ...activity, progress: { ...activity.progress, phase: "selecting" } }] }))
      .toBe("Selecting files for search...");
    expect(resolveThinkingActivityLabel({ activities: [{ ...activity, status: "done" }] }))
      .not.toContain("120 searched");
  });

  // Live workers outrank planned checklist rows.
  it("lets a running worker outrank the first open plan row", () => {
    expect(
      resolveThinkingActivityLabel({
        progressSteps: [{ label: "Wire middleware", state: "pending" }],
        progressRunning: true,
        workers: [
          worker({
            id: "w1",
            agent_type: "repo-researcher",
            brief: "Survey auth module boundaries",
          }),
        ],
      }),
    ).toBe("Survey auth module boundaries...");
  });

  it("uses batch phase when it beats investigate surface copy", () => {
    expect(
      resolveThinkingActivityLabel({
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_investigate",
        },
        batchPhase: "integrate",
      }),
    ).toBe("Combining results...");
  });

  it("prefers batch phase over weaker synthesis surface copy", () => {
    expect(
      resolveThinkingActivityLabel({
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_synthesis",
        },
        batchPhase: "synthesize",
      }),
    ).toBe("Putting it together...");
  });

  // This gap equals BATCH_PHASE_COMBINE_GAP.
  it("combines batch phase with a close runner-up worker label", () => {
    expect(
      resolveThinkingActivityLabel({
        batchPhase: "dispatch",
        workers: [worker({ id: "w1", agent_type: "explore" })],
      }),
    ).toBe("Starting workers · Running a worker...");
  });

  it("uses rich worker label with task brief", () => {
    expect(
      resolveThinkingActivityLabel({
        workers: [
          worker({
            id: "w1",
            agent_type: "repo-researcher",
            brief: "Survey auth module boundaries",
          }),
        ],
      }),
    ).toBe("Survey auth module boundaries...");
  });

  it("counts several in-flight workers", () => {
    expect(
      resolveThinkingActivityLabel({
        workers: [
          worker({
            id: "w1",
            agent_type: "path-explorer",
            brief: "Map auth entrypoints",
            started_at: "2026-01-01T00:00:02Z",
          }),
          worker({
            id: "w2",
            agent_type: "repo-researcher",
            brief: "Survey session ledger",
            started_at: "2026-01-01T00:00:01Z",
          }),
        ],
      }),
    ).toBe("Running 2 workers · Map auth entrypoints...");
  });

  it("defers to coordinator surface over workflow phase on host turns", () => {
    const run: WorkflowRun = {
      id: "run-1",
      session_id: "s1",
      workflow_id: "plan",
      workflow_version: "1",
	  revision: 1,
      status: "running",
      current_phase: "research",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };
    expect(
      resolveThinkingActivityLabel({
        sessionId: "s1",
        activeWorkflowRun: run,
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_investigate",
          activity_label: "Exploring the project",
        },
      }),
    ).toBe("Exploring the project...");
  });

  it("maps implement boot and work phases to plain-language labels", () => {
    const boot: WorkflowRun = {
      id: "run-1",
      session_id: "s1",
      workflow_id: "implement",
      workflow_version: "1",
	  revision: 1,
      status: "running",
      current_phase: "boot",
      ui: { current_phase_label: "Looking around" },
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };
    const work = {
      ...boot,
      current_phase: "work",
      ui: { current_phase_label: "Diving in" },
    };
    expect(
      resolveThinkingActivityLabel({ sessionId: "s1", activeWorkflowRun: boot }),
    ).toBe("Looking around...");
    expect(
      resolveThinkingActivityLabel({ sessionId: "s1", activeWorkflowRun: work }),
    ).toBe("Diving in...");
  });

  it("uses workflow phase as a weak fallback when no live signal is present", () => {
    const run: WorkflowRun = {
      id: "run-1",
      session_id: "s1",
      workflow_id: "plan",
      workflow_version: "1",
	  revision: 1,
      status: "running",
      current_phase: "research",
      ui: { current_phase_label: "Researching the project" },
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };
    expect(
      resolveThinkingActivityLabel({
        sessionId: "s1",
        activeWorkflowRun: run,
      }),
    ).toBe("Researching the project...");
  });

  it.each(["approval", "answer"])("shows the %s hold above stale phase and checklist activity", (kind) => {
    const run: WorkflowRun = {
      id: "review",
      session_id: "s1",
      workflow_id: "custom-review",
      workflow_version: "1",
      revision: 2,
      status: "running",
      current_phase: "review",
      ui: {
        current_phase_label: "Reviewing",
        human_approval_awaiting: kind === "approval",
        pending_feedback: kind === "answer" ? { phase_id: "review", prompt: "Which time?" } : undefined,
      },
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };
    const input = {
      sessionId: "s1",
      activeWorkflowRun: run,
      coordinatorLoop: { host_turn: true, activity_label: "Getting the plan ready" },
      batchPhase: "integrate" as const,
      progressSteps: [{ label: "Revise the plan", state: "pending" as const }],
      progressRunning: false,
    };
    expect(resolveThinkingActivityLabel(input)).toBe(`Waiting for your ${kind}...`);
    // A real read while answering feedback remains visible.
    expect(resolveThinkingActivityLabel({
      ...input,
      messages: [assistantWithTool("read-review", "read", { path: "blueprint.md" })],
    })).toBe("Reading · blueprint.md...");
    for (const status of ["complete", "canceled", "failed", "interrupted"] as const) {
      expect(collectThinkingActivityCandidates({
        ...input,
        activeWorkflowRun: { ...run, status },
      }).some((candidate) => candidate.weight === ACTIVITY_LABEL_WEIGHTS.humanReview)).toBe(false);
    }
    expect(collectThinkingActivityCandidates({
      ...input,
      sessionId: "another-session",
    }).some((candidate) => candidate.weight === ACTIVITY_LABEL_WEIGHTS.humanReview)).toBe(false);
  });

  it("shows provisional closeout copy during guarded synthesis turns", () => {
    expect(
      resolveThinkingActivityLabel({
        llmTurnActivity: {
          status: "active",
          provisionalHidden: true,
        },
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_synthesis",
          provisional_hidden: true,
        },
      }),
    ).toBe("Putting it together...");
  });

  // The explicit visibility flag is the sole closeout signal.
  it("ignores a guarded closeout surface that does not declare provisional_hidden", () => {
    expect(
      resolveThinkingActivityLabel({
        llmTurnActivity: { status: "active", guarded: true },
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_synthesis",
          guarded: true,
        },
      }),
    ).not.toBe("Putting it together...");
  });

  it("labels the foreground tool while a retained process is also running", () => {
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "bg-1",
      stream: "stdout",
      text: "working",
      end_offset: 0,
      running: true,
    });
    expect(
      resolveThinkingActivityLabel({
        sessionId: "s1",
        messages: [
          { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
          assistantWithTool("a1", "grep", { pattern: "foo" }),
        ],
      }),
    ).toBe("Searching · foo...");
  });

  it("does not present a retained process as current turn activity", () => {
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "bg-1",
      stream: "stdout",
      text: "working",
      end_offset: 0,
      running: true,
    });
    expect(
      resolveThinkingActivityLabel({
        sessionId: "s1",
      }),
    ).toBe("Thinking...");
  });

  it("omits any iteration stamp on host turns", () => {
    expect(
      resolveThinkingActivityLabel({
        messages: [
          { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
          assistantWithTool("a1", "grep", { pattern: "foo" }),
        ],
        coordinatorLoop: {
          host_turn: true,
          surface: "implement_investigate",
          iteration: 3,
        },
      }),
    ).toBe("Searching · foo...");
  });

  describe("waiting on the provider", () => {
    // Canonical kind labels take precedence over user-authored instance labels.
    const providers = [
      { id: "anthropic-1", kind: "anthropic", label: "Anthropic 1" },
      { id: "ollama-gpubox", kind: "ollama", label: "Ollama (gpubox)" },
    ] as unknown as ProviderMeta[];
    const providerKinds = [
      { kind: "anthropic", label: "Anthropic" },
      { kind: "ollama", label: "Ollama" },
    ] as unknown as ProviderKindTemplate[];

    it("names the provider and model while a call is in flight", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            waitPhase: "awaiting_response",
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting for a response");
    });

    it("outranks a running tool", () => {
      expect(
        resolveThinkingActivityLabel({
          messages: [
            { id: "u1", role: "user" as const, origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
            assistantWithTool("a1", "command", { command: "go test ./..." }),
          ],
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            waitPhase: "awaiting_response",
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting for a response");
    });

    it("formats capacity_backoff countdown from host nextRetryAt without asserting a send at zero", () => {
      const nowMs = Date.parse("2026-12-13T05:00:00Z");
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            waitPhase: "capacity_backoff",
            nextRetryAt: "2026-12-13T05:00:18Z",
          },
          nowMs,
          providers,
          providerKinds,
        }),
      ).toBe("Provider temporarily unavailable. Retrying in 18 seconds.");

      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            waitPhase: "capacity_backoff",
            nextRetryAt: "2026-12-13T05:00:01Z",
          },
          nowMs,
          providers,
          providerKinds,
        }),
      ).toBe("Provider temporarily unavailable. Retrying in 1 second.");

      // Reaching zero holds at 0 seconds without asserting a send occurred.
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            waitPhase: "capacity_backoff",
            nextRetryAt: "2026-12-13T04:59:55Z",
          },
          nowMs,
          providers,
          providerKinds,
        }),
      ).toBe("Provider temporarily unavailable. Retrying in 0 seconds.");
    });

    it("preserves normal activity once waitPhase clears after response headers arrive", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
          },
          providers,
          providerKinds,
        }),
      ).toBe("Thinking...");
    });

    it("counts retries so a throttled provider reads apart from a slow one", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            retry: { attempt: 2, maxAttempts: 3, reason: "status" },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on Anthropic · retrying 2/3...");
    });

    it("counts capacity retries the same way as throttle retries", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            retry: { attempt: 2, maxAttempts: 3, reason: "capacity" },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on Anthropic · retrying 2/3...");
    });

    it("says a provider went quiet, and for how long, rather than just retrying", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            retry: {
              attempt: 2,
              maxAttempts: 2,
              reason: "silent",
              silenceMs: 30_000,
            },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on Anthropic · went quiet 30s, retrying 2/2...");
    });

    it("still names silence when the host reported no duration", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            retry: { attempt: 2, maxAttempts: 2, reason: "silent" },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on Anthropic · went quiet, retrying 2/2...");
    });

    it("separates a request that never landed from one that went unanswered", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            retry: { attempt: 2, maxAttempts: 2, reason: "unreachable" },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on Anthropic · no answer, retrying 2/2...");
    });

    it("names a cooling slot as still busy", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            retry: { attempt: 1, maxAttempts: 1, reason: "cooldown" },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on Anthropic · still busy...");
    });

    it("drops the retry tail once the call stops being reissued and preserves normal activity", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
          },
          providers,
          providerKinds,
        }),
      ).toBe("Thinking...");
    });

    // Waiting labels use the canonical provider kind on explicit non-capacity retries.
    it("names the provider, not the instance", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "ollama-gpubox",
            retry: { attempt: 2, maxAttempts: 3, reason: "status" },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on Ollama · retrying 2/3...");
    });

    it("falls back to the instance label when the kind has no template", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "anthropic-1",
            retry: { attempt: 2, maxAttempts: 3, reason: "status" },
          },
          providers,
          providerKinds: [],
        }),
      ).toBe("Waiting on Anthropic 1 · retrying 2/3...");
    });

    it("falls back to the provider id when the catalog has no entry", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "active",
            provider: "ollama-spare",
            retry: { attempt: 2, maxAttempts: 3, reason: "status" },
          },
          providers,
          providerKinds,
        }),
      ).toBe("Waiting on ollama-spare · retrying 2/3...");
    });

    it("contributes nothing once the call is no longer active", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: {
            status: "done",
            provider: "anthropic-1",
          },
          providers,
          providerKinds,
        }),
      ).toBe("Thinking...");
    });

    // The turn label resumes after the provider request completes.
    it("yields to the turn's own label between calls", () => {
      expect(
        resolveThinkingActivityLabel({
          llmTurnActivity: { status: "done", provider: "anthropic-1" },
          coordinatorLoop: {
            host_turn: true,
            surface: "implement_synthesis",
            provisional_hidden: true,
          },
          providers,
          providerKinds,
        }),
      ).toBe("Putting it together...");
    });
  });

  describe("running tool names its object", () => {
    const turn = (tool: string, args: Record<string, unknown>): Message[] => [
      { id: "u1", role: "user" as const, origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
      assistantWithTool("a1", tool, args),
    ];

    it("pairs the pack verb with the chicklet object", () => {
      expect(
        resolveThinkingActivityLabel({
          messages: turn("command", { command: "go test ./internal/confine/..." }),
        }),
      ).toBe("Running command · go test ./internal/confine/...");
    });

    it("uses the kind verb when the pack declares no running label", () => {
      expect(
        resolveThinkingActivityLabel({
          messages: turn("read", { path: "src/components/chatview/Composer.tsx" }),
        }),
      ).toBe("Reading · src/components/chatview/Composer.tsx...");
      // Kind verb covers live write when no pack running label is declared.
      expect(
        resolveThinkingActivityLabel({
          messages: turn("write", { path: "chat-utilities.css" }),
        }),
      ).toBe("Writing · chat-utilities.css...");
      // Pack labels override kind verbs.
      expect(
        resolveThinkingActivityLabel({
          messages: turn("restore_version", { path: "chat-utilities.css" }),
        }),
      ).toBe("Restoring file · chat-utilities.css...");
      // A retired tool reads from its own historical entry.
      expect(
        resolveThinkingActivityLabel({
          messages: turn("edit", { path: "chat-utilities.css" }),
        }),
      ).toBe("Writing · chat-utilities.css...");
    });

    it("falls back to the standalone verb when no object resolves", () => {
      // Kind verbs cover tools without pack labels.
      expect(
        resolveThinkingActivityLabel({ messages: turn("read", {}) }),
      ).toBe("Reading files...");
      // Object-free pack labels remain complete phrases.
      expect(
        resolveThinkingActivityLabel({ messages: turn("stat", {}) }),
      ).toBe("Checking files...");
    });

    // Uncatalogued tools use the generic verb.
    it("uses the generic verb only for an uncatalogued tool", () => {
      expect(
        resolveThinkingActivityLabel({
          messages: turn("mcp__thing__do", {}),
        }),
      ).toBe("Using a tool...");
    });

    it("keeps the background-command verb and still names the command", () => {
      expect(
        resolveThinkingActivityLabel({
          messages: turn("command", { command: "npm run dev", background: true }),
        }),
      ).toBe("Running a background command · npm run dev...");
    });

    // A cut marker replaces the thinking suffix.
    it("marks a composed line that had to be cut", () => {
      const label = resolveThinkingActivityLabel({
        messages: turn("command", { command: "x".repeat(200) }),
      });
      expect(Array.from(label)).toHaveLength(72);
      expect(label.startsWith("Running command · xxx")).toBe(true);
      expect(label.endsWith("…")).toBe(true);
      expect(label.endsWith("...")).toBe(false);
    });

    // Code-point slicing keeps surrogate pairs intact.
    it("cuts on code points, not UTF-16 units", () => {
      const label = resolveThinkingActivityLabel({
        messages: turn("command", { command: "🙂".repeat(200) }),
      });
      expect(label).not.toContain("�");
      expect(label.endsWith("…")).toBe(true);
      // The rendered line contains no lone surrogate.
      expect(/[\uD800-\uDFFF]/u.test(label.replace(/[\uD800-\uDBFF][\uDC00-\uDFFF]/gu, "")))
        .toBe(false);
    });

    it("an unadmitted wait uses the generic label without a structured object", () => {
      expect(
        resolveThinkingActivityLabel({
          messages: turn("wait", { conditions: [{ kind: "process_done" }] }),
        }),
      ).toBe("Waiting...");
    });
  });

  it("findLatestRunningToolInTurn skips orientation tools", () => {
    const messages: Message[] = [
      { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
      assistantWithTool("a1", "update_progress", { replace: [{ label: "x" }] }),
      assistantWithTool("a2", "read", { path: "README.md" }),
    ];
    expect(findLatestRunningToolInTurn(messages)?.tool).toBe("read");
  });

  it("collectThinkingActivityCandidates orders by weight", () => {
    const candidates = collectThinkingActivityCandidates({
      messages: [
        { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "go", created_at: "t" },
        assistantWithTool("a1", "command", { command: "sleep 1" }),
      ],
      coordinatorLoop: { host_turn: true, surface: "implement_investigate" },
      progressSteps: [{ label: "Ship fix", state: "pending" }],
      progressRunning: true,
      batchPhase: "integrate",
      workers: [worker({ id: "w1" })],
      llmTurnActivity: { status: "active" },
    });

    const top = candidates.reduce((best, next) =>
      next.weight > best.weight ? next : best,
    );
    expect(top.source).toBe("running_tool");
    expect(top.weight).toBe(ACTIVITY_LABEL_WEIGHTS.runningTool);
  });

  it("falls back to Thinking when no stronger signal exists", () => {
    expect(resolveThinkingActivityLabel({})).toBe("Thinking...");
  });

  it("uses prompt in flight when it is the only live signal", () => {
    expect(
      resolveThinkingActivityLabel({
        promptStarting: true,
        llmTurnActivity: undefined,
      }),
    ).toBe("Sending your message...");
  });

  it("labels local loopback http_request as Testing endpoint", () => {
    expect(
      resolveThinkingActivityLabel({
        messages: [
          { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "test", created_at: "t" },
          assistantWithTool("a1", "http_request", { url: "http://localhost:3000/signin" }),
        ],
      }),
    ).toBe("Testing endpoint · http://localhost:3000/signin...");
  });

  it("labels remote http_request as Sending HTTP request", () => {
    expect(
      resolveThinkingActivityLabel({
        messages: [
          { id: "u1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "test", created_at: "t" },
          assistantWithTool("a1", "http_request", { url: "https://api.github.com/repos" }),
        ],
      }),
    ).toBe("Sending HTTP request · https://api.github.com/repos...");
  });

  it("indexes tool results in one pass independent of call count and preserves first-match trimmed-ID semantics", () => {
    const userMsg: Message = {
      id: "u-turn",
      role: "user",
      origin: "user",
      authority: "user",
      trust_tier: "trusted",
      content: "run",
      created_at: "t",
    };
    const calls = Array.from({ length: 100 }, (_, i) => ({
      id: `call-${i}`,
      name: "read",
      args: { path: `file-${i}.ts` },
    }));
    const assistantMsg: Message = {
      id: " a-1 ",
      role: "assistant",
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      content: "",
      created_at: "t",
      tool_calls: calls,
    };
    const results: Message[] = calls.slice(0, 99).map((c, i) => ({
      id: `res-${i}`,
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "trusted",
      content: "ok",
      created_at: "t",
      tool_result: {
        tool: "read",
        assistant_message_id: "a-1",
        tool_call_id: ` ${c.id} `,
        content: "ok",
        outcome: "completed",
      },
    }));
    const raw = [userMsg, assistantMsg, ...results];
    let arrayReads = 0;
    const proxied = new Proxy(raw, {
      get(target, prop) {
        if (typeof prop === "string" && /^\d+$/.test(prop)) arrayReads += 1;
        return Reflect.get(target, prop);
      },
    });

    const found = findLatestRunningToolInTurn(proxied);
    expect(found?.toolCallId).toBe("call-99");
    // One indexing pass plus one turn pass: strictly linear, not quadratic in call count.
    expect(arrayReads).toBeLessThanOrEqual(raw.length * 3);
  });

  it("refreshes the result index when a tool result is added or replaced in the same array", () => {
    const messages: Message[] = [
      {
        id: "u1",
        role: "user",
        origin: "user",
        authority: "user",
        trust_tier: "trusted",
        content: "go",
        created_at: "t",
      },
      assistantWithTool("a1", "read", { path: "main.go" }),
    ];
    expect(resolveThinkingActivityLabel({ messages })).toBe("Reading · main.go...");

    // Mutating the same array reference with a completed result clears the running state.
    const callId = messages[1]!.tool_calls![0]!.id;
    messages.push({
      id: "res-1",
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "trusted",
      content: "done",
      created_at: "t",
      tool_result: {
        tool: "read",
        assistant_message_id: "a1",
        tool_call_id: callId,
        content: "done",
        outcome: "completed",
      },
    });
    expect(findLatestRunningToolInTurn(messages)).toBeUndefined();
    expect(resolveThinkingActivityLabel({ messages })).toBe("Thinking...");
  });
});
