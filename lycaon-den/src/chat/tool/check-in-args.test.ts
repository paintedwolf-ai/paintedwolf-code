import { createRoot, flush } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { ChatContentReference, Message } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { clearChatContentCache } from "../transcript/content/chat-content-reader.ts";
import { createTranscriptDisplayProjector } from "../transcript/projection/transcript-display-projection.ts";
import { asWorkerChildSession, checkInTools, checkInTranscript } from "../transcript/test/transcript-catalog.ts";
import { useCheckInFacts } from "./check-in-args.ts";

const reference = (text: string): ChatContentReference => ({
  field: "tool_args", tool_call_id: "call", sha256: "revision", total_runes: Array.from(text).length, size_bytes: text.length, rows: 1,
});

/**
 * The catalog's check-in transcript with every check-in's arguments compacted
 * behind a reference, as the host sends oversized arguments.
 */
function compacted(messages: readonly Message[], tool: string): Message[] {
  return messages.map((message) => {
    if (message.role === "assistant" && message.tool_calls?.some((call) => call.name === tool)) {
      return { ...message, tool_calls: message.tool_calls.map((call) =>
        call.name === tool ? { ...call, args: {}, args_ref: reference(JSON.stringify(call.args)) } : call) };
    }
    if (message.tool_result?.tool === tool) return { ...message, tool_result: { ...message.tool_result, tool_args: {} } };
    return message;
  });
}

describe("check-ins behind an argument reference", () => {
  for (const tool of checkInTools("note")) {
    it(`reads ${tool.tool}'s text and reply request through the retained-content reader`, async () => {
      clearChatContentCache();
      const original = checkInTranscript(tool, 1, true);
      const args = original.flatMap((m) => m.tool_calls ?? []).find((call) => call.name === tool.tool)!.args;
      const project = createTranscriptDisplayProjector();
      const [items] = project(asWorkerChildSession(compacted(original, tool.tool)), undefined, { verboseMode: false });
      const note = items!.flatMap((item) => item.kind === "assistant" && item.note ? [item] : [])[0]!;
      expect(note.text).toBe("");
      const retained = note.note!.retainedArgs!;
      expect(retained.textKey).toBe(tool.textKey);

      const text = JSON.stringify(args);
      const getChatContent = vi.fn(async (...[sessionId, messageId, ref, position]: Parameters<LycaonClient["getChatContent"]>) => {
        expect([sessionId, messageId, ref]).toEqual(["child", retained.messageId, retained.reference]);
        if (!("offset" in position)) throw new Error("expected a range read");
        return { text, end_offset: Array.from(text).length, rows: [] };
      });
      const client = stubClient({ getChatContent } as never);
      const facts = createRoot((dispose) => {
        onTestFinished(dispose);
        return useCheckInFacts({ note: () => note.note, text: () => note.text, client: () => client, sessionId: () => "child" });
      });
      flush();
      expect(facts()).toEqual({ text: "", needsReply: false });
      // The read settles through a bounded chain of promises; no clock is involved.
      for (let turn = 0; turn < 20 && !facts()?.text; turn++) {
        await Promise.resolve();
        flush();
      }
      expect(getChatContent).toHaveBeenCalled();
      expect(facts()).toEqual({ text: args[tool.textKey], needsReply: true });
    });
  }
});
