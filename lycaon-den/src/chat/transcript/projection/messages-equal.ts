import type { Message } from "../../../api/types.ts";
import { sameWireValue } from "./wire-equal.ts";
import { MESSAGE_LIVE_STATUS } from "../../../api/vocab.generated.ts";

/** Compare persisted message rows across a refetch. */
export function messagesEqual(
  a: readonly Message[],
  b: readonly Message[],
): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  if (a.length === 0) return true;

  for (let i = 0; i < a.length; i++) {
    if (a[i]!.id !== b[i]!.id) return false;
    if (!messageLiveFieldsEqual(a[i]!, b[i]!)) return false;
  }
  return true;
}

/** Durable sequence orders snapshots; unsequenced deltas update only open rows. */
export function latestMessageSnapshot(
  existing: Message,
  incoming: Message,
): Message {
  const incomingSeq = incoming.seq ?? 0;
  const existingSeq = existing.seq ?? 0;
  if (incomingSeq > 0) {
    return existingSeq > incomingSeq ? existing : incoming;
  }
  const existingFinalized = existingSeq > 0 && existing.status === MESSAGE_LIVE_STATUS.COMPLETE;
  return existingFinalized ? existing : incoming;
}

/**
 * Compare every field of two message rows, including any the wire adds later. `seq` is
 * compared too: a caller that keeps its row on "equal" must still hold the newest seq,
 * or latestMessageSnapshot would later accept an older snapshot over it.
 */
export function messageLiveFieldsEqual(left: Message, right: Message): boolean {
  if (left === right) return true;
  const leftFields = left as Record<string, unknown>;
  const rightFields = right as Record<string, unknown>;
  for (const key of Object.keys(leftFields)) {
    if (!messageFieldEqual(key, leftFields, rightFields)) return false;
  }
  for (const key of Object.keys(rightFields)) {
    if (Object.hasOwn(leftFields, key)) continue;
    if (!messageFieldEqual(key, leftFields, rightFields)) return false;
  }
  return true;
}

/** Absent, undefined and null all mean the wire omitted the field. */
function messageFieldEqual(
  key: string,
  left: Record<string, unknown>,
  right: Record<string, unknown>,
): boolean {
  const a = left[key];
  const b = right[key];
  if (a == null || b == null) return a == null && b == null;
  return sameWireValue(a, b);
}
