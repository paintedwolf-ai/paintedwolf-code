import { readFileSync } from "node:fs";
import path from "node:path";
import { parse as parseYaml } from "yaml";
import { describe, expect, it } from "vitest";
import { MESSAGE_KIND_DEN_PRESENTATION, MESSAGE_KIND_PRESENTATION } from "../../../api/message-kinds.generated.ts";
import type { Message, MessageKind, ToolResult } from "../../../api/types.ts";
import { fileEditPreviewFixture } from "../../../test/file-edit-fixture.ts";
import { acceptedReport, oneStepProgram } from "../test/transcript-catalog.ts";
import { createTranscriptDisplayProjector } from "./transcript-display-projection.ts";

type ChatItem = { step?: true; result?: string; message?: string };
type Relations = { relations: Record<string, { write?: { operations: { id: string; chat: ChatItem }[] } }> };

const RELATIONS = parseYaml(readFileSync(path.resolve(
  import.meta.dirname,
  "../../../../../lycaon/config/packs/painted-wolf/platform/tools/record-relations.yaml",
), "utf8")) as Relations;
const OPERATIONS = Object.values(RELATIONS.relations).flatMap((relation) => relation.write?.operations ?? []);

/** One value of each fact on a call's result that shows a written row. */
const RESULT_FACTS: Record<string, Partial<ToolResult>> = {
  notes: { notes: [{ text: "Found the cause." }] },
  worker_report: { worker_report: acceptedReport("Done.") },
  promotion_previews: { promotion_previews: [fileEditPreviewFixture({ path: "a.go", before: "", after: "package a\n" })] },
};

const AT = "2027-01-01T10:00:00Z";

function drawn(fact: Partial<ToolResult>) {
  const call = { id: "c1", name: "command", args: { command: "sqlite3" } };
  const messages: Message[] = [
    { id: "a1", ord: 1, role: "assistant", origin: "model", authority: "none", trust_tier: "trusted", content: "", tool_calls: [call], created_at: AT },
    {
      id: "r1", ord: 2, role: "tool", origin: "tool", authority: "none", trust_tier: "untrusted", content: "ok", created_at: AT,
      tool_result: {
        content: "ok", tool: call.name, tool_call_id: call.id, assistant_message_id: "a1", tool_args: call.args, outcome: "completed",
        command_program: oneStepProgram("Change chat records"), ...fact,
      },
    },
  ];
  return createTranscriptDisplayProjector()(messages, undefined, { verboseMode: false })[0];
}

describe("the rows that the chat shows", () => {
  it("draws every fact that the relation catalog names", () => {
    const named = new Set(OPERATIONS.flatMap(({ chat }) => chat.result ? [chat.result] : []));
    expect(named.size).toBeGreaterThan(0);
    expect([...named].sort()).toEqual(Object.keys(RESULT_FACTS).sort());
    for (const name of named) expect(drawn(RESULT_FACTS[name]!), name).not.toEqual(drawn({}));
  });

  it("draws every kind of message that the relation catalog names", () => {
    const named = new Set(OPERATIONS.flatMap(({ chat }) => chat.message ? [chat.message as MessageKind] : []));
    expect(named.size).toBeGreaterThan(0);
    for (const kind of named) {
      expect(MESSAGE_KIND_DEN_PRESENTATION[kind], kind).toBeDefined();
      expect(MESSAGE_KIND_DEN_PRESENTATION[kind], kind).not.toBe(MESSAGE_KIND_PRESENTATION.HIDDEN);
    }
  });
});
