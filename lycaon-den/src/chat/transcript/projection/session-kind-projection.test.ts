import { describe, expect, it } from "vitest";
import type { Message } from "../../../api/types.ts";
import { asWorkerChildSession, noteResult, noteTranscript, questionTranscript, transcriptCatalog } from "../test/transcript-catalog.ts";
import { createTranscriptDisplayProjector } from "./transcript-display-projection.ts";
import type { DisplayTranscriptItem } from "./transcript-item-model.ts";

function project(messages: readonly Message[], verboseMode: boolean): DisplayTranscriptItem[] {
  return createTranscriptDisplayProjector()(messages, undefined, { verboseMode })[0] ?? [];
}

describe("one projection for every session", () => {
  for (const { name, messages } of transcriptCatalog()) {
    for (const verboseMode of [false, true]) {
      it(`projects ${name} identically as a chat and as a worker child session (verbose ${verboseMode})`, () => {
        const chat = project(messages, verboseMode);
        expect(chat.length).toBeGreaterThan(0);
        const child = project(asWorkerChildSession(messages), verboseMode);
        expect(child.map(({ from: _from, ...item }: DisplayTranscriptItem & { from?: unknown }) => item)).toEqual(chat);
      });
    }
  }

  it("draws tool calls only inside activity groups and never as standalone rows", () => {
    for (const { messages } of transcriptCatalog()) {
      const kinds = new Set(project(asWorkerChildSession(messages), false).map((item) => item.kind));
      expect(kinds.has("tool")).toBe(false);
      expect(kinds.has("checkpoint")).toBe(false);
    }
  });

  it("draws the coordinator's assignment as the round's opening user item", () => {
    for (const { messages } of transcriptCatalog()) {
      const child = asWorkerChildSession(messages);
      const assignment = child.find((message) => message.kind === "worker_assignment")!;
      expect(project(child, false)[0]).toMatchObject({ kind: "user", key: assignment.id, text: assignment.content, from: "coordinator" });
      expect(project(messages, false)[0]).not.toHaveProperty("from");
    }
  });

  it("places a child session's approvals in the Approvals section of their interval", () => {
    const { messages } = transcriptCatalog().find((entry) => entry.messages.some((m) => m.tool_result?.checkpoint_decision))!;
    const decisions = messages.flatMap((m) => m.tool_result?.checkpoint_decision ? [m.tool_result.checkpoint_decision.checkpoint_id] : []);
    const groups = project(asWorkerChildSession(messages), false)
      .flatMap((item) => item.kind === "activity_group" ? [item] : []);
    expect(groups.flatMap((group) => group.approvals.map((a) => a.meta.checkpoint_id))).toEqual(decisions);
    for (const group of groups.filter((g) => g.approvals.length > 0)) {
      expect(group.sectionOrder).toContain("approvals");
    }
  });
});

describe("a round's close-out", () => {
  const closeout = () => asWorkerChildSession(
    transcriptCatalog().find((entry) => entry.messages.some((m) => m.tool_result?.worker_report))!.messages,
  );

  it("draws the accepted report as the round's answer with its verified evidence", () => {
    const messages = closeout();
    const accepted = messages.find((m) => m.tool_result?.worker_report)!;
    const items = project(messages, false);
    const answer = items.at(-1);
    expect(answer).toEqual({
      kind: "assistant",
      key: accepted.id,
      text: accepted.tool_result!.worker_report!.report.brief,
      grounding: accepted.tool_result!.worker_report!.grounding,
    });
    expect(items.every((item) => item.kind !== "activity_group" ||
      item.entries.every((entry) => entry.kind !== "tool" || entry.part.messageId !== accepted.id))).toBe(true);
  });

  it("keeps a refused close-out attempt as an activity in the round's group", () => {
    const messages = closeout();
    const refused = messages.find((m) => m.role === "tool" && m.tool_result?.outcome === "error")!;
    const group = project(messages, false).find((item) => item.kind === "activity_group")!;
    expect(group.kind === "activity_group" &&
      group.entries.some((entry) => entry.kind === "tool" && entry.part.messageId === refused.id)).toBe(true);
  });

  it("ends the interval at the answer, so later work starts a new group", () => {
    const messages = closeout();
    const later = { ...messages.at(-2)!, id: "later", ord: 99, tool_calls: [{ id: "later-c0", name: "read", args: { path: "c.go" } }] };
    const laterResult: Message = {
      ...messages.at(-1)!, id: "later-r0", ord: 100,
      tool_result: { content: "ok", tool: "read", tool_call_id: "later-c0", assistant_message_id: "later", outcome: "completed" },
    };
    const kinds = project([...messages, later, laterResult], false).map((item) => item.kind);
    expect(kinds).toEqual(["user", "activity_group", "assistant", "activity_group"]);
  });
});

describe("notes to the coordinator", () => {
  const notesOf = (items: readonly DisplayTranscriptItem[]) =>
    items.flatMap((item) => item.kind === "assistant" && item.note ? [item] : []);

  for (const count of [0, 1, 3]) {
    it(`splits a round with ${count} notes into ${count + 1} activity groups`, () => {
      const items = project(asWorkerChildSession(noteTranscript(count)), false);
      expect(notesOf(items).map((note) => note.text)).toEqual(Array.from({ length: count }, (_, i) => `Note ${i + 1}`));
      expect(items.map((item) => item.kind)).toEqual([
        "user",
        ...Array.from({ length: count }, () => ["activity_group", "assistant"]).flat(),
        "activity_group",
      ]);
    });
  }

  it("carries the reply request", () => {
    expect(notesOf(project(noteTranscript(1, true), false))[0]?.note).toEqual({ needsReply: true });
    expect(notesOf(project(noteTranscript(1, false), false))[0]?.note).toEqual({ needsReply: false });
  });

  /** The round with its one note's result changed. */
  const changed = (change: (result: NonNullable<Message["tool_result"]>) => Partial<NonNullable<Message["tool_result"]>>) =>
    noteTranscript(1).map((message): Message => message.tool_result?.notes
      ? { ...message, tool_result: { ...message.tool_result, ...change(message.tool_result) } }
      : message);

  it("keeps the command's row when the call also did something else", () => {
    const { command_program: program } = noteResult("");
    const [activity] = program!.activities!;
    for (const messages of [
      changed(() => ({ records_changed: ["notes", "plan"] })),
      changed(() => ({ command_program: { ...program!, activities: [activity!, { ...activity!, id: "activity-2" }] } })),
      changed(() => ({ command_program: { ...program!, activities: [{ ...activity!, execution_count: 2 }] } })),
    ]) {
      const items = project(messages, false);
      expect(items.map((item) => item.kind)).toEqual(["user", "activity_group", "assistant", "activity_group"]);
      expect(items[1]!.kind === "activity_group" && items[1]!.entries).toHaveLength(2);
    }
  });

  it("draws every note of one command, each under a key of its own", () => {
    const notes = notesOf(project(changed(() => ({ notes: [{ text: "First" }, { text: "Second", needs_reply: true }] })), false));
    expect(notes.map((note) => [note.text, note.note?.needsReply])).toEqual([["First", false], ["Second", true]]);
    expect(new Set(notes.map((note) => note.key)).size).toBe(2);
  });
});

describe("questions to the coordinator", () => {
  it("keeps the asking command in its group and ends the interval at the answer's question card", () => {
    const messages = asWorkerChildSession(questionTranscript());
    const answer = messages.find((message) => message.kind === "worker_decision_answer")!;
    const items = project(messages, false);
    expect(items.map((item) => item.kind)).toEqual(["user", "activity_group", "workflow_feedback", "activity_group"]);
    expect(items[2]).toMatchObject({ kind: "workflow_feedback", key: answer.id, meta: answer.workflow_feedback });
    expect(items.filter((item) => item.kind === "user")).toHaveLength(1);
  });
});
