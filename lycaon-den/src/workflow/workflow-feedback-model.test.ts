import { describe, expect, it } from "vitest";
import type {
  Message,
  PendingFeedback,
  WorkflowFeedbackMeta,
  WorkflowRun,
} from "../api/types.ts";
import {
  askUserComposerPlaceholder,
  askUserDockMeta,
  pendingAskFeedbackEntry,
  pendingWorkflowFeedback,
  retainAskDockMeta,
  workflowFeedbackComposerPlaceholder,
} from "./workflow-feedback-model.ts";

function run(overrides: Partial<WorkflowRun>): WorkflowRun {
  return {
    id: "run-1",
    session_id: "sess-1",
    workflow_id: "options",
    workflow_version: "1",
    status: "running",
    current_phase: "intake",
    created_at: "2026-06-30T00:00:00Z",
    updated_at: "2026-06-30T00:00:00Z",
    ...overrides,
	revision: overrides.revision ?? 1,
  };
}

describe("pendingWorkflowFeedback", () => {
  it("returns the feedback when a running run awaits an answer", () => {
    const r = run({
      ui: { current_phase_label: "Waiting for input", pending_feedback: { phase_id: "intake", prompt: "What now?" } },
    });
    expect(pendingWorkflowFeedback(r)).toEqual({
      phase_id: "intake",
      prompt: "What now?",
    });
  });

  it("ignores non-running runs", () => {
    const r = run({
      status: "paused",
      ui: { current_phase_label: "Waiting for input", pending_feedback: { phase_id: "intake", prompt: "What now?" } },
    });
    expect(pendingWorkflowFeedback(r)).toBeUndefined();
  });

  it("ignores blank or absent prompts", () => {
    expect(pendingWorkflowFeedback(run({ ui: { current_phase_label: "Working" } }))).toBeUndefined();
    expect(
      pendingWorkflowFeedback(
        run({ ui: { current_phase_label: "Waiting for input", pending_feedback: { phase_id: "intake", prompt: "  " } } }),
      ),
    ).toBeUndefined();
  });

  it("handles null/undefined runs", () => {
    expect(pendingWorkflowFeedback(null)).toBeUndefined();
    expect(pendingWorkflowFeedback(undefined)).toBeUndefined();
  });
});

describe("askUserComposerPlaceholder", () => {
  it("uses Type your answer for text / no options", () => {
    expect(askUserComposerPlaceholder({ response_type: "text" })).toBe("Type your answer…");
    expect(askUserComposerPlaceholder({ response_type: "single_choice", options: [] })).toBe(
      "Type your answer…",
    );
  });

  it("uses Describe another answer only when allow_other is true and options are present", () => {
    expect(
      askUserComposerPlaceholder({
        response_type: "single_choice",
        options: ["a", "b"],
        allow_other: true,
      }),
    ).toBe("Describe another answer…");
    expect(
      askUserComposerPlaceholder({
        response_type: "single_choice",
        options: ["a", "b"],
        allow_other: false,
      }),
    ).not.toBe("Describe another answer…");
    expect(
      askUserComposerPlaceholder({
        response_type: "single_choice",
        options: ["a", "b"],
      }),
    ).not.toBe("Describe another answer…");
  });
});

describe("workflowFeedbackComposerPlaceholder", () => {
  it("signposts the composer only while feedback is pending", () => {
    const r = run({
      ui: { current_phase_label: "Waiting for input", pending_feedback: { phase_id: "intake", prompt: "What now?" } },
    });
    expect(workflowFeedbackComposerPlaceholder(r)).toBe("Type your answer…");
    expect(
      workflowFeedbackComposerPlaceholder(r, {
        response_type: "single_choice",
        options: ["a"],
        allow_other: true,
      }),
    ).toBe("Describe another answer…");
    expect(workflowFeedbackComposerPlaceholder(run({ ui: { current_phase_label: "Working" } }))).toBeUndefined();
  });
});

describe("pendingAskFeedbackEntry", () => {
  it("finds the latest unanswered message for the phase", () => {
    const messages: Message[] = [
      {
        id: "m1",
        role: "system", origin: "host" as const, authority: "system" as const, trust_tier: "trusted" as const,
        kind: "workflow_feedback",
        content: "old",
        workflow_run_id: "run-1",
        workflow_feedback: {
          phase_id: "ask-1",
          prompt: "old",
          response_type: "text",
          answer: "done",
        },
        created_at: "2026-01-01T00:00:00Z",
      },
      {
        id: "m2",
        role: "system", origin: "host" as const, authority: "system" as const, trust_tier: "trusted" as const,
        kind: "workflow_feedback",
        content: "live",
        workflow_run_id: "run-1",
        workflow_feedback: {
          phase_id: "ask-1",
          prompt: "live",
          response_type: "single_choice",
          options: ["a", "b"],
        },
        created_at: "2026-01-01T00:01:00Z",
      },
    ];
    expect(pendingAskFeedbackEntry(messages, "ask-1")).toEqual({
      meta: messages[1]!.workflow_feedback,
      entryKey: "m2",
      runId: "run-1",
    });
  });

  it("matches the active run and ignores older runs or messages without a run id", () => {
    const oldRunMsg: Message = {
      id: "m-run1",
      role: "system",
      origin: "host",
      authority: "system",
      trust_tier: "trusted",
      kind: "workflow_feedback",
      content: "old run question",
      workflow_run_id: "run-1",
      workflow_feedback: {
        phase_id: "intake",
        prompt: "Old run?",
        response_type: "single_choice",
        options: ["old-a", "old-b"],
      },
      created_at: "2026-01-01T00:00:00Z",
    };
    const noRunIdMsg: Message = {
      id: "m-orphan",
      role: "system",
      origin: "host",
      authority: "system",
      trust_tier: "trusted",
      kind: "workflow_feedback",
      content: "missing run id",
      workflow_feedback: {
        phase_id: "intake",
        prompt: "Orphan?",
        response_type: "single_choice",
        options: ["orphan-a"],
      },
      created_at: "2026-01-01T00:01:00Z",
    };
    const newRunMsg: Message = {
      id: "m-run2",
      role: "system",
      origin: "host",
      authority: "system",
      trust_tier: "trusted",
      kind: "workflow_feedback",
      content: "new run question",
      workflow_run_id: "run-2",
      workflow_feedback: {
        phase_id: "intake",
        prompt: "New run?",
        response_type: "single_choice",
        options: ["new-x", "new-y"],
      },
      created_at: "2026-01-01T00:02:00Z",
    };

    // Before run-2's message arrives, neither run-1's message nor a run-less message matches run-2.
    expect(pendingAskFeedbackEntry([oldRunMsg, noRunIdMsg], "intake", "run-2")).toBeUndefined();
    // Once run-2's message arrives, it matches run-2.
    expect(pendingAskFeedbackEntry([oldRunMsg, noRunIdMsg, newRunMsg], "intake", "run-2")).toEqual({
      meta: newRunMsg.workflow_feedback,
      entryKey: "m-run2",
      runId: "run-2",
    });
  });
});

describe("askUserDockMeta", () => {
  it("prefers transcript meta when phase matches", () => {
    const pending = { phase_id: "ask-1", prompt: "from latch" };
    const entry = {
      phase_id: "ask-1",
      prompt: "from card",
      response_type: "single_choice" as const,
      options: ["a"],
    };
    expect(askUserDockMeta(pending, entry)).toEqual(entry);
  });

  it("fails closed when the latch omits response_type", () => {
    expect(askUserDockMeta({ phase_id: "ask-1", prompt: "Scope?" })).toBeUndefined();
    expect(
      askUserDockMeta({ phase_id: "ask-1", prompt: "Scope?", response_type: "text" }),
    ).toEqual({
      phase_id: "ask-1",
      prompt: "Scope?",
      response_type: "text",
    });
  });

  it("projects host single_choice and multi_choice options and allow_other without a transcript announcement", () => {
    expect(
      askUserDockMeta(
        {
          phase_id: "pick-multi",
          prompt: "Select targets",
          response_type: "multi_choice",
          options: ["linux", "macos", "windows"],
          allow_other: true,
        },
        undefined,
      ),
    ).toEqual({
      phase_id: "pick-multi",
      prompt: "Select targets",
      response_type: "multi_choice",
      options: ["linux", "macos", "windows"],
      allow_other: true,
      artifact_id: undefined,
      artifact_ids: undefined,
      purpose: undefined,
      secret: undefined,
    });
    expect(
      askUserDockMeta(
        {
          phase_id: "pick-single",
          prompt: "Choose one mode",
          response_type: "single_choice",
          options: ["fast", "thorough"],
          allow_other: false,
        },
        undefined,
      ),
    ).toEqual({
      phase_id: "pick-single",
      prompt: "Choose one mode",
      response_type: "single_choice",
      options: ["fast", "thorough"],
      allow_other: false,
      artifact_id: undefined,
      artifact_ids: undefined,
      purpose: undefined,
      secret: undefined,
    });
  });
});

describe("retainAskDockMeta", () => {
  const pending: PendingFeedback = {
    phase_id: "intake",
    prompt: "Pick one",
    response_type: "single_choice",
    options: ["red", "blue"],
  };
  const entryMeta: WorkflowFeedbackMeta = {
    phase_id: "intake",
    prompt: "Pick one",
    response_type: "single_choice",
    options: ["red", "blue"],
  };

  it("keeps the held object when the transcript row drops out from under it for the same run", () => {
    const first = askUserDockMeta(pending, entryMeta);
    const rebuilt = askUserDockMeta(pending, undefined);
    expect(rebuilt).not.toBe(first);

    const held = retainAskDockMeta(undefined, first, "intake", "run-1");
    expect(held?.meta).toBe(first);
    expect(retainAskDockMeta(held, rebuilt, "intake", "run-1")?.meta).toBe(first);
  });

  it("keeps the held object when the row returns for the same run", () => {
    const held = retainAskDockMeta(
      undefined,
      askUserDockMeta(pending, undefined),
      "intake",
      "run-1",
    );
    expect(retainAskDockMeta(held, askUserDockMeta(pending, entryMeta), "intake", "run-1")?.meta).toBe(
      held?.meta,
    );
  });

  it("adopts a genuinely changed question for the same run and phase", () => {
    const held = retainAskDockMeta(undefined, entryMeta, "intake", "run-1");
    const changed: WorkflowFeedbackMeta = { ...entryMeta, options: ["red", "green"] };
    expect(retainAskDockMeta(held, changed, "intake", "run-1")?.meta).toBe(changed);
  });

  it("drops everything when the phase or run changes or the dock cannot mount", () => {
    const held = retainAskDockMeta(undefined, entryMeta, "intake", "run-1");
    const next: WorkflowFeedbackMeta = { ...entryMeta, phase_id: "review" };
    expect(retainAskDockMeta(held, next, "review", "run-1")?.meta).toBe(next);
    expect(retainAskDockMeta(held, next, null, "run-1")).toBeUndefined();
    // A phase with no row yet keeps nothing from the previous phase.
    expect(retainAskDockMeta(held, undefined, "review", "run-1")).toBeUndefined();
    // A new run with the same phase and no response_type yet keeps nothing from the old run.
    expect(retainAskDockMeta(held, undefined, "intake", "run-2")).toBeUndefined();
  });
});
