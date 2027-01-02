import type { CheckpointDecisionMeta, CommandProgramReceipt, Message, ToolCall, ToolResult, WorkerReportAcceptance } from "../../../api/types.ts";
import { fileEditPreviewFixture } from "../../../test/file-edit-fixture.ts";
import { MESSAGE_ROLE } from "../../../api/vocab.generated.ts";

/** Transcripts whose rows every session kind can hold, for checks that one projection serves them all. */
export type CatalogTranscript = { name: string; messages: Message[] };

const AT = "2026-12-07T10:00:00Z";

function builder() {
  let ord = 0;
  const next = () => ++ord;
  const user = (id: string, content: string): Message => ({
    id, ord: next(), role: "user", origin: "user", authority: "user", trust_tier: "trusted", content, created_at: AT,
  });
  const calls = (id: string, toolCalls: ToolCall[], content = ""): Message => ({
    id, ord: next(), role: "assistant", origin: "model", authority: "none", trust_tier: "trusted", content,
    tool_calls: toolCalls, created_at: AT,
  });
  const result = (id: string, assistant: Message, call: ToolCall, extra: Partial<ToolResult> = {}): Message => ({
    id, ord: next(), role: "tool", origin: "tool", authority: "none", trust_tier: "untrusted", content: "ok",
    tool_result: {
      content: "ok", tool: call.name, tool_call_id: call.id, assistant_message_id: assistant.id,
      tool_args: call.args, outcome: "completed", ...extra,
    },
    created_at: AT,
  });
  const note = (id: string, content: string): Message => ({
    id, ord: next(), role: "assistant", origin: "model", authority: "none", trust_tier: "trusted", kind: "agent_note",
    content, created_at: AT,
  });
  const answer = (id: string, content: string): Message => ({
    id, ord: next(), role: "assistant", origin: "model", authority: "none", trust_tier: "trusted", content,
    draft_status: "committed", created_at: AT,
  });
  /** One assistant row calling `tools` in order, each followed by its result. */
  const turn = (id: string, tools: [name: string, args: Record<string, unknown>, extra?: Partial<ToolResult>][]): Message[] => {
    const toolCalls = tools.map(([name, args], index) => ({ id: `${id}-c${index}`, name, args }));
    const assistant = calls(id, toolCalls);
    return [assistant, ...toolCalls.map((call, index) => result(`${id}-r${index}`, assistant, call, tools[index]![2]))];
  };
  /** The coordinator's answer to a question, as the host records it on the worker's session. */
  const decision = (id: string, prompt: string, answer: string): Message => ({
    id, ord: next(), role: "user", origin: "user", authority: "user", trust_tier: "trusted", kind: "worker_decision_answer",
    content: `Coordinator answered: ${answer}`,
    workflow_feedback: { prompt, response_type: "single_choice", options: [answer, "Stop"], answer, resolved_by: "coordinator" },
    created_at: AT,
  });
  return { user, calls, result, note, answer, turn, decision, next };
}

/** What the host states on the result of a command whose one step left `text` for the coordinator. */
export function noteResult(text: string, needsReply = false): Partial<ToolResult> {
  return { notes: [{ text, ...(needsReply ? { needs_reply: true } : {}) }], records_changed: ["notes"], command_program: oneStepProgram("Send a message") };
}

/** A settled program whose one step ran once. */
export function oneStepProgram(label: string): CommandProgramReceipt {
  return {
    id: "program-1", parent_receipt_id: "receipt-1", language_version: 1, catalog_digest: "catalog", source_digest: "source",
    source_ref: "source:1", state: "completed", detail_ref: "", started_at: AT,
    activities: [{
      id: "activity-1", group: "Changing chat records", headline_tier: 1, label, subject: "", outcome: "Completed", state: "completed",
      execution_count: 1, execution_ids: ["execution-1"], spans: [],
    }],
  };
}

const INSERT_ROW = { command: 'sqlite3 "$db/records.db" "INSERT INTO …"' };

/** A worker round that asks one question between two tool turns and gets its answer. */
export function questionTranscript(): Message[] {
  const b = builder();
  return [
    b.user("u1", "Implement the change"),
    ...b.turn("w0", [["read", { path: "a.go" }]]),
    ...b.turn("ask", [["command", INSERT_ROW]]),
    b.decision("answer", "Which approach?", "Keep the API"),
    ...b.turn("w1", [["command", { command: "go test" }]]),
  ];
}

/** A worker round that leaves `count` notes, each between two tool turns. */
export function noteTranscript(count: number, needsReply = false): Message[] {
  const b = builder();
  const messages: Message[] = [b.user("u1", "Implement the change"), ...b.turn("w0", [["read", { path: "a.go" }]])];
  for (let i = 1; i <= count; i++) {
    messages.push(...b.turn(`note-${i}`, [["command", INSERT_ROW, noteResult(`Note ${i}`, needsReply)]]));
    messages.push(...b.turn(`w${i}`, [["command", { command: `go test ./step${i}` }]]));
  }
  return messages;
}

const approval = (id: string, status: CheckpointDecisionMeta["status"]): CheckpointDecisionMeta => ({
  checkpoint_id: id, kind: "tool_approval", status, tool: "command", subject: "make test",
});

export const acceptedReport = (brief: string): WorkerReportAcceptance => ({
  worker_id: "job-1",
  report: { leg_status: "complete", brief },
  grounding: { traced: true, cited_evidence: [{ handle: "command#1", tool_call_id: "w-c0", verdict: "traced" }] },
});

export function transcriptCatalog(): CatalogTranscript[] {
  const toolOnly = builder();
  const notes = builder();
  const approvals = builder();
  const writes = builder();
  const workers = builder();
  const closeout = builder();
  return [
    { name: "questions to the coordinator", messages: questionTranscript() },
    { name: "notes to the coordinator", messages: noteTranscript(2) },
    {
      name: "tool-only turns",
      messages: [
        toolOnly.user("u1", "Look around"),
        ...toolOnly.turn("a1", [["read", { path: "a.go" }], ["grep", { pattern: "TODO" }]]),
        ...toolOnly.turn("a2", [["command", { command: "go test ./..." }]]),
        toolOnly.answer("a3", "Done."),
      ],
    },
    {
      name: "notes between tool calls",
      messages: [
        notes.user("u1", "Fix it"),
        ...notes.turn("a1", [["read", { path: "a.go" }]]),
        notes.note("n1", "Found the cause."),
        ...notes.turn("a2", [["edit", { path: "a.go" }]]),
        notes.note("n2", "Testing now."),
        ...notes.turn("a3", [["command", { command: "go test" }]]),
        notes.answer("a4", "Fixed."),
      ],
    },
    {
      name: "approvals",
      messages: [
        approvals.user("u1", "Run the suite"),
        ...approvals.turn("a1", [["command", { command: "make test" }, { checkpoint_decision: approval("cp-1", "approved") }]]),
        ...approvals.turn("a2", [["command", { command: "make lint" }, { checkpoint_decision: approval("cp-2", "rejected") }]]),
        approvals.answer("a3", "Lint was rejected."),
      ],
    },
    {
      name: "writes",
      messages: [
        writes.user("u1", "Write the file"),
        ...writes.turn("a1", [["write", { path: "a.ts" }, {
          file_edit_previews: [fileEditPreviewFixture({ path: "a.ts", after: "one\n" })],
        }]]),
        ...writes.turn("a2", [["edit", { path: "a.ts" }, {
          file_edit_previews: [fileEditPreviewFixture({ path: "a.ts", before: "one\n", after: "two\n" })],
        }]]),
        writes.answer("a3", "Written."),
      ],
    },
    {
      name: "workers",
      messages: [
        workers.user("u1", "Delegate"),
        ...workers.turn("a1", [
          ["task", { name: "reviewer" }, { dispatch: { worker_id: "sub-1" } }],
          ["read", { path: "b.go" }],
        ]),
        workers.answer("a2", "Dispatched."),
      ],
    },
    {
      name: "round close-out",
      messages: [
        closeout.user("u1", "Implement the change"),
        ...closeout.turn("w", [["command", { command: "go test" }]]),
        ...closeout.turn("refused", [["complete_leg", { brief: "Too early" }, { outcome: "error", codes: ["COMPLETE_LEG_STATUS_REQUIRED"] }]]),
        ...closeout.turn("accepted", [["complete_leg", { brief: "Implemented and tested." }, { worker_report: acceptedReport("Implemented and tested.") }]]),
      ],
    },
  ];
}

/**
 * The same rows as a worker's child session holds them: every row carries its
 * round's job and the opening request is the coordinator's assignment.
 */
export function asWorkerChildSession(messages: readonly Message[], jobId = "job-1"): Message[] {
  const opening = messages.find((message) => message.role === MESSAGE_ROLE.USER && message.kind === undefined);
  return messages.map((message) => ({
    ...message,
    worker_id: jobId,
    ...(message === opening ? { kind: "worker_assignment" as const } : {}),
  }));
}
