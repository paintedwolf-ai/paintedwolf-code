import type { Message } from "../../api/types.ts";
import { MESSAGE_ROLE } from "../../api/vocab.generated.ts";

export type TranscriptToolCallRows = Record<string, Record<string, Message>>;

function callKeys(row: Message): string[] {
  if (row.role === MESSAGE_ROLE.ASSISTANT) {
    return row.tool_calls?.flatMap(call => call.id.trim() ? ["$" + call.id.trim()] : []) ?? [];
  }
  const callId = row.role === MESSAGE_ROLE.TOOL ? row.tool_result?.tool_call_id?.trim() : undefined;
  return callId ? ["$" + callId] : [];
}

export function updateTranscriptToolCallRows(
  index: TranscriptToolCallRows,
  row: Message,
  previous?: Message,
): void {
  if (previous) {
    for (const key of callKeys(previous)) {
      const rows = index[key];
      if (!rows) continue;
      delete rows["$" + previous.id];
      if (Object.keys(rows).length === 0) delete index[key];
    }
  }
  for (const key of callKeys(row)) {
    (index[key] ??= {})["$" + row.id] = row;
  }
}

export function indexTranscriptToolCallRows(messages: readonly Message[]): TranscriptToolCallRows {
  const index: TranscriptToolCallRows = {};
  for (const row of messages) updateTranscriptToolCallRows(index, row);
  return index;
}

/** Select the call and result rows needed to explain one live activity. */
export function transcriptRowsForActiveCall(
  index: TranscriptToolCallRows,
  callId: string,
  toolName: string,
): Message[] {
  return Object.values(index["$" + callId] ?? {}).filter(row => row.role === MESSAGE_ROLE.TOOL ||
    row.tool_calls?.some(call => call.id.trim() === callId && call.name.trim().toLowerCase() === toolName));
}
