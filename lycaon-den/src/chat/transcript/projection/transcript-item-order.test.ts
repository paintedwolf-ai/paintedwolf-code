import { describe, expect, it } from "vitest";
import type { Message } from "../../../api/types.ts";
import { buildTranscriptOrder } from "./transcript-item-order.ts";

const row = (fields: Partial<Message> & Pick<Message, "id" | "role" | "ord">): Message => ({
  origin: "model",
  authority: "none",
  trust_tier: "trusted",
  content: "",
  created_at: "2026-01-01T00:00:00Z",
  ...fields,
});

const carrier = row({ id: "carrier", role: "assistant", ord: 1, tool_calls: [{ id: "c1", name: "read", args: {} }] });
const plain = row({ id: "plain", role: "assistant", ord: 1 });
const between = row({ id: "between", role: "user", ord: 2, origin: "user", authority: "user" });

describe("buildTranscriptOrder", () => {
  it("seats a note with the carrier the host named, wherever its own row falls", () => {
    for (const named of ["carrier", "plain", "missing", undefined]) {
      for (const interleaved of [false, true]) {
        const note = row({ id: "note", role: "assistant", kind: "agent_note", ord: 3, note_carrier_id: named });
        const messages = interleaved ? [carrier, plain, between, note] : [carrier, plain, note];
        const order = buildTranscriptOrder(messages);
        const attached = named === "carrier";
        expect(order.noteIds.has("note"), `${named} ${interleaved}`).toBe(attached);
        expect(order.ordById.get("note"), `${named} ${interleaved}`).toBe(attached ? 1 : 3);
      }
    }
  });
});
