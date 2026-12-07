import { describe, expect, it } from "vitest";
import type { Message } from "../../../api/types.ts";
import { asWorkerChildSession, transcriptCatalog } from "../testdata/catalog/transcript-catalog.ts";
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
        expect(project(asWorkerChildSession(messages), verboseMode)).toEqual(chat);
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
