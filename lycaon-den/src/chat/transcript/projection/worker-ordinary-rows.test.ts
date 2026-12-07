import { describe, expect, it } from "vitest";
import type { ActionDescriptor, Message } from "../../../api/types.ts";
import { createTranscriptDisplayProjector } from "./transcript-display-projection.ts";
import type { ActivityGroupItem, ActivitySpanEntry } from "./transcript-item-model.ts";
import { messagesToTranscriptItems, finalizeTranscriptItems } from "./transcript-items.ts";

const USER_BASE = {
  role: "user" as const,
  origin: "user" as const,
  authority: "user" as const,
  trust_tier: "trusted" as const,
};

const ASST_BASE = {
  role: "assistant" as const,
  origin: "model" as const,
  authority: "none" as const,
  trust_tier: "trusted" as const,
};

const TOOL_BASE = {
  role: "tool" as const,
  origin: "tool" as const,
  authority: "none" as const,
  trust_tier: "untrusted" as const,
};

function toolIds(entries: readonly ActivitySpanEntry[]): string[] {
  return entries
    .filter((entry): entry is Extract<ActivitySpanEntry, { kind: "tool" }> => entry.kind === "tool")
    .map((entry) => entry.part.toolCallId);
}

function projectChat(messages: readonly Message[]) {
  const raw = messagesToTranscriptItems(messages, { layout: "chat", verboseMode: false });
  return finalizeTranscriptItems(raw, { layout: "chat", verboseMode: false, messages });
}

describe("ordinary worker rows projection", () => {
  it("projects read, task, instruct_worker, and command into one Activities section with four entries", () => {
    const messages: Message[] = [
      { ...USER_BASE, id: "u1", ord: 1, content: "Audit and fix", created_at: "2026-01-01T00:00:01Z" },
      {
        ...ASST_BASE,
        id: "a1",
        ord: 2,
        content: "",
        tool_calls: [{ id: "tc-read", name: "read", args: { path: "src/app.ts" } }],
        created_at: "2026-01-01T00:00:02Z",
      },
      {
        ...TOOL_BASE,
        id: "r1",
        ord: 3,
        content: "export const ok = true;",
        tool_result: {
          content: "export const ok = true;",
          tool: "read",
          tool_call_id: "tc-read",
          assistant_message_id: "a1",
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:03Z",
      },
      {
        ...ASST_BASE,
        id: "a2",
        ord: 4,
        content: "",
        tool_calls: [
          {
            id: "tc-task",
            name: "task",
            args: { name: "auditor", agent_type: "implementer", brief: { goal: "Audit imports" } },
          },
        ],
        created_at: "2026-01-01T00:00:04Z",
      },
      {
        ...TOOL_BASE,
        id: "r2",
        ord: 5,
        content: '{"status":"enqueued"}',
        tool_result: {
          content: '{"status":"enqueued"}',
          tool: "task",
          tool_call_id: "tc-task",
          assistant_message_id: "a2",
          dispatch: { worker_id: "job-1", agent_type: "implementer" },
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:05Z",
      },
      {
        ...ASST_BASE,
        id: "a3",
        ord: 6,
        content: "",
        tool_calls: [
          {
            id: "tc-instruct",
            name: "instruct_worker",
            args: { worker: "auditor", instructions: "Also check tests" },
          },
        ],
        created_at: "2026-01-01T00:00:06Z",
      },
      {
        ...TOOL_BASE,
        id: "r3",
        ord: 7,
        content: '{"status":"queued"}',
        tool_result: {
          content: '{"status":"queued"}',
          tool: "instruct_worker",
          tool_call_id: "tc-instruct",
          assistant_message_id: "a3",
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:07Z",
      },
      {
        ...ASST_BASE,
        id: "a4",
        ord: 8,
        content: "",
        tool_calls: [{ id: "tc-cmd", name: "command", args: { command: "go test ./..." } }],
        created_at: "2026-01-01T00:00:08Z",
      },
      {
        ...TOOL_BASE,
        id: "r4",
        ord: 9,
        content: "ok",
        tool_result: {
          content: "ok",
          tool: "command",
          tool_call_id: "tc-cmd",
          assistant_message_id: "a4",
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:09Z",
      },
      { ...USER_BASE, id: "u2", ord: 10, content: "Thanks", created_at: "2026-01-01T00:00:10Z" },
    ];

    const items = projectChat(messages);
    expect(items.map((item) => item.kind)).toEqual(["user", "activity_group", "user"]);
    const group = items[1] as ActivityGroupItem;
    expect(group.sectionOrder).toEqual(["activities"]);
    expect(toolIds(group.entries)).toEqual(["tc-read", "tc-task", "tc-instruct", "tc-cmd"]);
  });

  it("shows a pending task call in normal chat before its receipt arrives", () => {
    const messages: Message[] = [
      { ...USER_BASE, id: "u1", ord: 1, content: "Start worker", created_at: "2026-01-01T00:00:01Z" },
      {
        ...ASST_BASE,
        id: "a1",
        ord: 2,
        content: "",
        tool_calls: [
          {
            id: "tc-pending",
            name: "task",
            args: { name: "builder", agent_type: "implementer", brief: { goal: "Build feature" } },
          },
        ],
        created_at: "2026-01-01T00:00:02Z",
      },
    ];

    const items = projectChat(messages);
    expect(items.map((item) => item.kind)).toEqual(["user", "activity_group"]);
    const group = items[1] as ActivityGroupItem;
    expect(toolIds(group.entries)).toEqual(["tc-pending"]);
    const entry = group.entries[0];
    expect(entry?.kind).toBe("tool");
    if (entry?.kind === "tool") {
      expect(entry.part.status).toBe("running");
      expect(entry.part.title).toBe("builder");
    }
  });

  it("projects five worker dispatches into five entries in one Activities section", () => {
    const messages: Message[] = [
      { ...USER_BASE, id: "u1", ord: 1, content: "Fan out", created_at: "2026-01-01T00:00:01Z" },
    ];
    let ord = 2;
    for (let i = 1; i <= 5; i += 1) {
      const asstId = `a-${i}`;
      const callId = `tc-${i}`;
      messages.push(
        {
          ...ASST_BASE,
          id: asstId,
          ord: ord++,
          content: "",
          tool_calls: [{ id: callId, name: "task", args: { name: `worker-${i}`, brief: { goal: `Job ${i}` } } }],
          created_at: `2026-01-01T00:00:0${i}Z`,
        },
        {
          ...TOOL_BASE,
          id: `r-${i}`,
          ord: ord++,
          content: `{"job_id":"job-${i}","status":"enqueued"}`,
          tool_result: {
            content: `{"job_id":"job-${i}","status":"enqueued"}`,
            tool: "task",
            tool_call_id: callId,
            assistant_message_id: asstId,
            dispatch: { worker_id: `job-${i}` },
            outcome: "completed",
          },
          created_at: `2026-01-01T00:00:1${i}Z`,
        },
      );
    }

    const items = projectChat(messages);
    expect(items.map((item) => item.kind)).toEqual(["user", "activity_group"]);
    const group = items[1] as ActivityGroupItem;
    expect(toolIds(group.entries)).toEqual(["tc-1", "tc-2", "tc-3", "tc-4", "tc-5"]);
  });

  it("projects nested dispatches inside a worker transcript into the ordinary activity span", () => {
    const messages: Message[] = [
      { ...USER_BASE, id: "w-u1", ord: 1, content: "Do nested work", created_at: "2026-01-01T00:00:01Z" },
      {
        ...ASST_BASE,
        id: "w-a1",
        ord: 2,
        content: "",
        tool_calls: [
          { id: "w-read", name: "read", args: { path: "a.ts" } },
          { id: "w-task", name: "task", args: { name: "sub-worker", brief: { goal: "Subtask" } } },
        ],
        created_at: "2026-01-01T00:00:02Z",
      },
      {
        ...TOOL_BASE,
        id: "w-r1",
        ord: 3,
        content: "const a = 1;",
        tool_result: { content: "const a = 1;", tool: "read", tool_call_id: "w-read", assistant_message_id: "w-a1", outcome: "completed" },
        created_at: "2026-01-01T00:00:03Z",
      },
      {
        ...TOOL_BASE,
        id: "w-r2",
        ord: 4,
        content: '{"job_id":"sub-1"}',
        tool_result: {
          content: '{"job_id":"sub-1"}',
          tool: "task",
          tool_call_id: "w-task",
          assistant_message_id: "w-a1",
          dispatch: { worker_id: "sub-1" },
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:04Z",
      },
    ];

    const raw = messagesToTranscriptItems(messages, { layout: "worker", verboseMode: false });
    const projected = finalizeTranscriptItems(raw, { layout: "worker", verboseMode: false, messages });
    expect(projected.map((item) => item.kind)).toEqual(["user", "activity_span"]);
    const span = projected[1];
    expect(span?.kind).toBe("activity_span");
    if (span?.kind === "activity_span") {
      expect(toolIds(span.entries)).toEqual(["w-read", "w-task"]);
    }
  });

  it("preserves identical projection across live replay and earlier-page prepend", () => {
    const earlierPage: Message[] = [
      { ...USER_BASE, id: "u0", ord: 1, content: "Earlier prompt", created_at: "2026-01-01T00:00:01Z" },
      {
        ...ASST_BASE,
        id: "a0",
        ord: 2,
        content: "",
        tool_calls: [{ id: "tc-0", name: "delegate_dispatch", args: { name: "legacy-worker" } }],
        created_at: "2026-01-01T00:00:02Z",
      },
      {
        ...TOOL_BASE,
        id: "r0",
        ord: 3,
        content: '{"job_id":"job-0"}',
        tool_result: {
          content: '{"job_id":"job-0"}',
          tool: "delegate_dispatch",
          tool_call_id: "tc-0",
          assistant_message_id: "a0",
          dispatch: { worker_id: "job-0" },
          outcome: "completed",
        },
        created_at: "2026-01-01T00:00:03Z",
      },
      { ...ASST_BASE, id: "a0-reply", ord: 4, content: "Earlier done.", created_at: "2026-01-01T00:00:04Z" },
    ];
    const hostAction: ActionDescriptor = {
      label: "Worker finished",
      row_target: "background-worker",
      status: "done",
      ran: { text: "background-worker", noun: "target" },
      facts: [{ kind: "worker", role: "implementer", state: "complete" }],
      row: ["worker", "result"],
      links: [{ kind: "input" }, { kind: "output" }],
    };
    const laterPage: Message[] = [
      { ...USER_BASE, id: "u1", ord: 5, content: "Next prompt", created_at: "2026-01-01T00:00:05Z" },
      {
        ...ASST_BASE,
        id: "a1-host",
        ord: 6,
        origin: "host",
        content: "",
        tool_calls: [{ id: "task:job-bg", name: "task", args: {} }],
        created_at: "2026-01-01T00:00:06Z",
      },
      {
        ...TOOL_BASE,
        id: "r1-host",
        ord: 7,
        content: "<task/>",
        tool_result: {
          content: "<task/>",
          tool: "task",
          tool_call_id: "task:job-bg",
          assistant_message_id: "a1-host",
          action: hostAction,
          outcome: "completed",
        },
        worker_summary: {
          worker_id: "job-bg",
          worker_name: "background-worker",
          agent_type: "implementer",
          status: "complete",
          envelope: "<task/>",
        },
        created_at: "2026-01-01T00:00:07Z",
      },
    ];

    const full = [...earlierPage, ...laterPage];
    const projector = createTranscriptDisplayProjector();
    // Simulate later page loaded first, then earlier page prepended.
    projector(laterPage, undefined, { layout: "chat", verboseMode: false });
    const afterPrepend = projector(full, undefined, { layout: "chat", verboseMode: false })[0]!;
    const freshReplay = createTranscriptDisplayProjector()(full, undefined, { layout: "chat", verboseMode: false })[0]!;

    expect(afterPrepend.map((i) => ({ kind: i.kind, key: i.key }))).toEqual(
      freshReplay.map((i) => ({ kind: i.kind, key: i.key })),
    );
    expect(afterPrepend.map((i) => i.kind)).toEqual([
      "user",
      "activity_group",
      "assistant",
      "user",
      "activity_group",
    ]);
  });
});
