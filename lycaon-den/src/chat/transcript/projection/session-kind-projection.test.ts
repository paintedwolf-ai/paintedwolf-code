import { describe, expect, it } from "vitest";
import type { Message } from "../../../api/types.ts";
import { asWorkerChildSession, checkInTools, checkInTranscript, questionTranscript, transcriptCatalog } from "../test/transcript-catalog.ts";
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

describe("check-in notes", () => {
  const tools = checkInTools("note");

  it("has a note tool in the catalog", () => {
    expect(tools.length).toBeGreaterThan(0);
  });

  for (const tool of tools) {
    for (const count of [0, 1, 3]) {
      it(`splits a round with ${count} ${tool.tool} check-ins into ${count + 1} activity groups and ${count} notes`, () => {
        const items = project(asWorkerChildSession(checkInTranscript(tool, count)), false);
        const groups = items.filter((item) => item.kind === "activity_group");
        const notes = items.flatMap((item) => item.kind === "assistant" && item.note ? [item] : []);
        expect(groups).toHaveLength(count + 1);
        expect(notes.map((note) => note.text)).toEqual(Array.from({ length: count }, (_, i) => `Check-in ${i + 1}`));
        expect(items.map((item) => item.kind)).toEqual([
          "user",
          ...Array.from({ length: count }, () => ["activity_group", "assistant"]).flat(),
          "activity_group",
        ]);
        expect(groups.every((group) => group.kind === "activity_group" &&
          group.entries.every((entry) => entry.kind !== "tool" || entry.part.tool !== tool.tool))).toBe(true);
      });
    }

    it(`carries ${tool.tool}'s reply request as a typed fact`, () => {
      const [asking] = project(checkInTranscript(tool, 1, true), false)
        .flatMap((item) => item.kind === "assistant" && item.note ? [item] : []);
      const [telling] = project(checkInTranscript(tool, 1, false), false)
        .flatMap((item) => item.kind === "assistant" && item.note ? [item] : []);
      expect(asking?.note).toEqual({ needsReply: true });
      expect(telling?.note).toEqual({ needsReply: false });
    });

    it(`keeps a refused ${tool.tool} call as an activity`, () => {
      const messages = checkInTranscript(tool, 1).map((message): Message =>
        message.tool_result?.tool === tool.tool
          ? { ...message, tool_result: { ...message.tool_result, outcome: "rejected" } }
          : message);
      const items = project(messages, false);
      expect(items.some((item) => item.kind === "assistant" && item.note)).toBe(false);
      expect(items.map((item) => item.kind)).toEqual(["user", "activity_group"]);
      const group = items[1]!;
      expect(
        group.kind === "activity_group" &&
        group.entries.some((entry) => entry.kind === "tool" && entry.part.tool === tool.tool),
      ).toBe(true);
    });
  }
});

describe("check-in questions", () => {
  const tools = checkInTools("question");

  it("has a question tool in the catalog", () => {
    expect(tools.length).toBeGreaterThan(0);
  });

  for (const tool of tools) {
    it(`keeps a ${tool.tool} call in its group and ends the interval at the answer's question card`, () => {
      const messages = asWorkerChildSession(questionTranscript(tool));
      const answer = messages.find((message) => message.kind === "worker_decision_answer")!;
      const items = project(messages, false);
      expect(items.map((item) => item.kind)).toEqual(["user", "activity_group", "workflow_feedback", "activity_group"]);
      const group = items[1]!;
      expect(group.kind === "activity_group" &&
        group.entries.some((entry) => entry.kind === "tool" && entry.part.tool === tool.tool)).toBe(true);
      expect(items[2]).toMatchObject({ kind: "workflow_feedback", key: answer.id, meta: answer.workflow_feedback });
      expect(items.filter((item) => item.kind === "user")).toHaveLength(1);
    });

    it(`draws a waiting ${tool.tool} call as a running tool row in its group`, () => {
      const waiting = questionTranscript(tool).filter((message) =>
        !(message.role === "tool" && message.tool_result?.tool === tool.tool) && !message.workflow_feedback && !message.id.startsWith("w1"));
      const group = project(waiting, true).at(-1)!;
      expect(group.kind === "activity_group" && group.entries.at(-1)).toMatchObject({
        kind: "tool", part: { tool: tool.tool, status: "running" },
      });
    });
  }
});
