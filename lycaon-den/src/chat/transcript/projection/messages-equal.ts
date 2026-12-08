import type { Message } from "../../../api/types.ts";
import { sameWireValue } from "./wire-equal.ts";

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
  const existingFinalized = existingSeq > 0 && existing.status === "complete";
  return existingFinalized ? existing : incoming;
}

/**
 * Message keys that do not change what a row renders. Every other key, including any
 * the wire adds later, is compared.
 */
export const RENDER_NEUTRAL_MESSAGE_KEYS = {
  seq: "mutation clock; latestMessageSnapshot orders snapshots by it",
  ord: "creation ordinal stamped once at append; it places the row and is not its content",
} as const satisfies Partial<Record<keyof Message, string>>;

/** Compare fields rendered from a persisted message row. */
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
  if (Object.hasOwn(RENDER_NEUTRAL_MESSAGE_KEYS, key)) return true;
  const a = left[key];
  const b = right[key];
  if (a == null || b == null) return a == null && b == null;
  return sameWireValue(a, b);
}
