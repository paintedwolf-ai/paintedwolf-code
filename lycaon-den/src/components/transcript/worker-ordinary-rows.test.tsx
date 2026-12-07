import { render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ActionDescriptor, Message } from "../../api/types.ts";
import * as workerTranscriptModule from "../../chat/worker/worker-transcript.ts";
import { createAppStore } from "../../store/app-state.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { SessionTranscript } from "./transcript-viewport-test-harness.tsx";
import { resetSessionTranscriptChatTest } from "./session-transcript-chat-test-harness.ts";

function expandActivities(container: HTMLElement) {
  const toggle = container.querySelector<HTMLElement>(
    '[data-testid="activity-span-card"] > .den-transcript-disclosure-header',
  );
  flush(() => toggle?.click());
}

function makeInstrumentedStore() {
  const base = createAppStore();
  const forbiddenReads: string[] = [];
  const stateProxy = new Proxy(base.state, {
    get(target, prop, receiver) {
      if (prop === "workers" || prop === "board" || prop === "checkpoints") {
        forbiddenReads.push(String(prop));
      }
      return Reflect.get(target, prop, receiver);
    },
  });
  const store: AppStore = {
    ...base,
    state: stateProxy,
  };
  return { store, base, forbiddenReads };
}

describe("ordinary worker rows rendering", () => {
  afterEach(async () => {
    vi.restoreAllMocks();
    await resetSessionTranscriptChatTest();
  });

  it("renders worker rows with an empty roster and performs zero roster, board, checkpoint, or child-transcript reads", () => {
    const { store, forbiddenReads } = makeInstrumentedStore();
    let childTranscriptReads = 0;
    const realWorkerTranscriptRows = workerTranscriptModule.workerTranscriptRows;
    vi.spyOn(workerTranscriptModule, "workerTranscriptRows").mockImplementation(
      (cache, workerId) => {
        childTranscriptReads += 1;
        return realWorkerTranscriptRows(cache, workerId);
      },
    );

    const messages: Message[] = [
      {
        id: "u1",
        ord: 1,
        role: "user",
        origin: "user",
        authority: "user",
        trust_tier: "trusted",
        content: "Run workers",
        created_at: "2026-01-01T00:00:01Z",
      },
      {
        id: "a1",
        ord: 2,
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "",
        tool_calls: [
          { id: "tc-task", name: "task", args: { name: "auditor", agent_type: "implementer", brief: { goal: "Audit imports" } } },
          { id: "tc-legacy", name: "delegate_dispatch", args: { name: "legacy-bot", brief: { goal: "Legacy check" } } },
          { id: "tc-cancel", name: "worker_cancel", args: { worker: "auditor", reason: "No longer needed" } },
          { id: "tc-answer", name: "answer_decision", args: { worker: "auditor", answer: "Use strict mode" } },
        ],
        created_at: "2026-01-01T00:00:02Z",
      },
      {
        id: "r1",
        ord: 3,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: '{"job_id":"job-1","status":"enqueued"}',
        tool_result: {
          content: '{"job_id":"job-1","status":"enqueued"}',
          tool: "task",
          tool_call_id: "tc-task",
          assistant_message_id: "a1",
          dispatch: { worker_id: "job-1", agent_type: "implementer" },
          action: {
            label: "Start worker",
            row_target: "auditor",
            status: "done",
            ran: { text: "Audit imports", noun: "brief" },
            facts: [{ kind: "worker", role: "implementer", state: "started" }],
            row: ["worker", "result"],
            links: [{ kind: "input" }, { kind: "output" }],
          },
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:03Z",
      },
      {
        id: "r2",
        ord: 4,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: '{"job_id":"job-legacy"}',
        tool_result: {
          content: '{"job_id":"job-legacy"}',
          tool: "delegate_dispatch",
          tool_call_id: "tc-legacy",
          assistant_message_id: "a1",
          dispatch: { worker_id: "job-legacy", agent_type: "researcher" },
          action: {
            label: "Start worker",
            row_target: "legacy-bot",
            status: "done",
            ran: { text: "Legacy check", noun: "brief" },
            facts: [{ kind: "worker", role: "researcher", state: "complete" }],
            row: ["worker", "result"],
            links: [{ kind: "input" }, { kind: "output" }],
          },
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:04Z",
      },
      {
        id: "r3",
        ord: 5,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: '{"status":"stopping"}',
        tool_result: {
          content: '{"status":"stopping"}',
          tool: "worker_cancel",
          tool_call_id: "tc-cancel",
          assistant_message_id: "a1",
          action: {
            label: "Cancel worker",
            row_target: "auditor",
            status: "done",
            ran: { text: "No longer needed", noun: "message" },
            facts: [{ kind: "result", outcome: "cancellation_requested" }],
            row: ["worker", "result"],
            links: [{ kind: "input" }, { kind: "output" }],
          },
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:05Z",
      },
      {
        id: "r4",
        ord: 6,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: '{"status":"answered"}',
        tool_result: {
          content: '{"status":"answered"}',
          tool: "answer_decision",
          tool_call_id: "tc-answer",
          assistant_message_id: "a1",
          action: {
            label: "Answer decision",
            row_target: "auditor",
            status: "done",
            ran: { text: "Use strict mode", noun: "message" },
            facts: [{ kind: "result", outcome: "answered" }],
            row: ["worker", "result"],
            links: [{ kind: "input" }, { kind: "output" }],
          },
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:06Z",
      },
    ];

    const { container } = render(() => (
      <SessionTranscript
        layout="chat"
        sessionId="sess-1"
        messages={messages}
        workers={[]}
        checkpointAppStore={store}
      />
    ));

    expandActivities(container);
    const cards = container.querySelectorAll('[data-testid="action-card"]');
    expect(cards).toHaveLength(4);
    expect(cards[0]?.textContent).toContain("Start worker");
    expect(cards[0]?.textContent).toContain("auditor");
    expect(cards[0]?.textContent).toContain("Started");
    expect(cards[1]?.textContent).toContain("Start worker");
    expect(cards[1]?.textContent).toContain("legacy-bot");
    expect(cards[1]?.textContent).toContain("Finished");
    expect(cards[2]?.textContent).toContain("Cancel worker");
    expect(cards[2]?.textContent).toContain("Cancellation requested");
    expect(cards[3]?.textContent).toContain("Answer decision");
    expect(cards[3]?.textContent).toContain("Answered");

    // Expand an individual worker row card to prove details also make zero roster or child-transcript reads.
    const rowToggle = cards[0]?.querySelector<HTMLElement>(".den-transcript-disclosure-header");
    flush(() => rowToggle?.click());

    // Zero roster, board, checkpoint, or child-transcript reads from activity rows.
    expect(forbiddenReads).toEqual([]);
    expect(childTranscriptReads).toBe(0);
  });

  it("updates a round-starting row only on its message update while a queued instruction keeps Queued", () => {
    const startedAction: ActionDescriptor = {
      label: "Start worker",
      row_target: "fixer",
      status: "done",
      ran: { text: "Fix parser", noun: "brief" },
      facts: [{ kind: "worker", role: "implementer", state: "started" }],
      row: ["worker", "result"],
      links: [{ kind: "input" }, { kind: "output" }],
    };
    const finishedAction: ActionDescriptor = {
      ...startedAction,
      facts: [{ kind: "worker", role: "implementer", state: "complete" }],
      preview: { kind: "output", lines: [{ text: "Fixed parser edge case." }] },
    };
    const queuedAction: ActionDescriptor = {
      label: "Instruct worker",
      row_target: "fixer",
      status: "done",
      ran: { text: "Add regression test", noun: "message" },
      facts: [{ kind: "worker", role: "implementer", state: "queued" }],
      row: ["worker", "result"],
      links: [{ kind: "input" }, { kind: "output" }],
    };

    const baseMessages: Message[] = [
      { id: "u1", ord: 1, role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "Fix it", created_at: "t1" },
      {
        id: "a1",
        ord: 2,
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "",
        tool_calls: [
          { id: "tc-start", name: "task", args: { name: "fixer", brief: { goal: "Fix parser" } } },
          { id: "tc-queue", name: "instruct_worker", args: { worker: "fixer", instructions: "Add regression test" } },
        ],
        created_at: "t2",
      },
      {
        id: "r-start",
        ord: 3,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: '{"job_id":"job-1","status":"enqueued"}',
        tool_result: {
          content: '{"job_id":"job-1","status":"enqueued"}',
          tool: "task",
          tool_call_id: "tc-start",
          assistant_message_id: "a1",
          dispatch: { worker_id: "job-1", agent_type: "implementer" },
          action: startedAction,
          outcome: "completed",
        },
        created_at: "t3",
      },
      {
        id: "r-queue",
        ord: 4,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: '{"status":"queued"}',
        tool_result: {
          content: '{"status":"queued"}',
          tool: "instruct_worker",
          tool_call_id: "tc-queue",
          assistant_message_id: "a1",
          action: queuedAction,
          outcome: "completed",
        },
        created_at: "t4",
      },
    ];

    const [messages, setMessages] = createSignal<Message[]>(baseMessages);
    const { container } = render(() => (
      <SessionTranscript layout="chat" sessionId="sess-1" messages={messages()} workers={[]} />
    ));

    expandActivities(container);
    let cards = container.querySelectorAll('[data-testid="action-card"]');
    expect(cards).toHaveLength(2);
    expect(cards[0]?.textContent).toContain("Started");
    expect(cards[1]?.textContent).toContain("Queued");

    // Host rewrites the round-starting message on completion; queued instruction is untouched.
    flush(() =>
      setMessages((prev) =>
        prev.map((msg) =>
          msg.id === "r-start"
            ? {
                ...msg,
                tool_result: { ...msg.tool_result!, action: finishedAction },
                worker_summary: {
                  worker_id: "job-1",
                  worker_name: "fixer",
                  agent_type: "implementer",
                  status: "complete",
                  envelope: "<task/>",
                },
              }
            : msg,
        ),
      ),
    );

    cards = container.querySelectorAll('[data-testid="action-card"]');
    expect(cards[0]?.textContent).toContain("Finished");
    expect(cards[0]?.textContent).not.toContain("Completed");
    expect(cards[1]?.textContent).toContain("Queued");
  });

  it("renders host-origin pairs as Worker finished and Worker paused without double outcomes", () => {
    const messages: Message[] = [
      { id: "u1", ord: 1, role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "Run", created_at: "t1" },
      {
        id: "a-fin",
        ord: 2,
        role: "assistant",
        origin: "host",
        authority: "none",
        trust_tier: "trusted",
        content: "",
        tool_calls: [{ id: "task:job-fin", name: "task", args: {} }],
        created_at: "t2",
      },
      {
        id: "r-fin",
        ord: 3,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: "<task/>",
        tool_result: {
          content: "<task/>",
          tool: "task",
          tool_call_id: "task:job-fin",
          assistant_message_id: "a-fin",
          action: {
            label: "Worker finished",
            row_target: "worker-a",
            status: "done",
            ran: { text: "worker-a", noun: "target" },
            facts: [{ kind: "worker", role: "implementer", state: "complete" }],
            row: ["worker", "result"],
            links: [{ kind: "input" }, { kind: "output" }],
          },
          outcome: "completed",
        },
        created_at: "t3",
      },
      {
        id: "a-held",
        ord: 4,
        role: "assistant",
        origin: "host",
        authority: "none",
        trust_tier: "trusted",
        content: "",
        tool_calls: [{ id: "task:job-held", name: "task", args: {} }],
        created_at: "t4",
      },
      {
        id: "r-held",
        ord: 5,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: "<task/>",
        tool_result: {
          content: "<task/>",
          tool: "task",
          tool_call_id: "task:job-held",
          assistant_message_id: "a-held",
          action: {
            label: "Worker paused",
            row_target: "worker-c",
            status: "done",
            ran: { text: "worker-c", noun: "target" },
            facts: [{ kind: "worker", role: "implementer", state: "held" }],
            row: ["worker", "result"],
            links: [{ kind: "input" }, { kind: "output" }],
          },
          outcome: "completed",
        },
        created_at: "t5",
      },
    ];

    const { container } = render(() => (
      <SessionTranscript layout="chat" sessionId="sess-1" messages={messages} workers={[]} />
    ));

    expandActivities(container);
    const cards = container.querySelectorAll('[data-testid="action-card"]');
    expect(cards).toHaveLength(2);
    expect(cards[0]?.textContent).toContain("Worker finished");
    expect(cards[0]?.textContent).toContain("worker-a");
    expect(cards[0]?.textContent).toContain("Finished");
    expect(cards[0]?.textContent).not.toContain("Completed");
    expect(cards[1]?.textContent).toContain("Worker paused");
    expect(cards[1]?.textContent).toContain("worker-c");
    expect(cards[1]?.textContent).toContain("Paused");
    expect(cards[1]?.textContent).not.toContain("Completed");
  });
});
