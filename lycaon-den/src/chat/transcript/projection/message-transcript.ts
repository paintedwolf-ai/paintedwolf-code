import type { Message } from "../../../api/types.ts";
import { MESSAGE_ROLE, MESSAGE_VISIBILITY } from "../../../api/vocab.generated.ts";

/** Host row hidden from Den chat (internal kicks, ambient boundaries). */
export function isInternalTranscriptMessage(msg: Message): boolean {
  return msg.visibility === MESSAGE_VISIBILITY.INTERNAL;
}

/** Host synthetic user turns hidden from chat transcript (wire visibility). */
export function isInternalTranscriptUserMessage(msg: Message): boolean {
  return msg.role === MESSAGE_ROLE.USER && msg.visibility === MESSAGE_VISIBILITY.INTERNAL;
}

/** Whether a row belongs in the visible transcript. */
export function isDenTranscriptMessage(msg: Message): boolean {
  if (isInternalTranscriptMessage(msg)) return false;
  return true;
}

/** Whether a session contains any user-visible transcript row. */
export function hasDenTranscriptMessages(messages: readonly Message[]): boolean {
  return messages.some(isDenTranscriptMessage);
}
