import type { Message } from "../../api/types.ts";

export type ToolResultIndex = Map<string, Map<string, Message>>;

export function buildToolResultIndex(messages: readonly Message[]): ToolResultIndex {
  const byParent: ToolResultIndex = new Map();
  for (let i = 0; i < messages.length; i++) {
    const row = messages[i];
    if (row?.role !== "tool") continue;
    const parent = row.tool_result?.assistant_message_id?.trim();
    const call = row.tool_result?.tool_call_id?.trim();
    if (!parent || !call) continue;
    let calls = byParent.get(parent);
    if (!calls) {
      calls = new Map();
      byParent.set(parent, calls);
    }
    if (!calls.has(call)) calls.set(call, row);
  }
  return byParent;
}
