import type { Message } from "../api/types.ts";
import { indexTranscriptToolCallRows } from "../chat/session/transcript-tool-call-rows.ts";
import type { AppState } from "./app-state-model.ts";

/** Mutates a store array draft in place so unchanged slots keep their reactive identity. */
export function syncArray<T>(target: T[], next: readonly T[]): void {
  const common = Math.min(target.length, next.length);
  for (let i = 0; i < common; i++) {
    if (target[i] !== next[i]) target[i] = next[i]!;
  }
  if (next.length > target.length) {
    for (let i = target.length; i < next.length; i++) target.push(next[i]!);
  } else if (next.length < target.length) {
    target.splice(next.length, target.length - next.length);
  }
}

/** Mutates a store record draft in place so unchanged keys do not invalidate readers. */
export function syncRecord<T>(target: Record<string, T>, next: Readonly<Record<string, T>>): void {
  if (target === next) return;
  for (const key of Object.keys(target)) {
    if (!(key in next)) delete target[key];
  }
  for (const [key, value] of Object.entries(next)) {
    if (target[key] !== value) target[key] = value;
  }
}

/** Synchronizes a transcript window draft in place without replacing nested store containers. */
export function syncTranscriptWindow(
  target: AppState["transcript"],
  next: AppState["transcript"],
  preserveRevision = false,
): void {
  if (target === next) return;
  if (target.hasMoreBefore !== next.hasMoreBefore) target.hasMoreBefore = next.hasMoreBefore;
  if (target.hasMoreAfter !== next.hasMoreAfter) target.hasMoreAfter = next.hasMoreAfter;
  if (target.hasTailGap !== next.hasTailGap) target.hasTailGap = next.hasTailGap;
  if (target.bounds && next.bounds) {
    if (target.bounds.firstOrd !== next.bounds.firstOrd) target.bounds.firstOrd = next.bounds.firstOrd;
    if (target.bounds.lastOrd !== next.bounds.lastOrd) target.bounds.lastOrd = next.bounds.lastOrd;
  } else if (target.bounds !== next.bounds) {
    target.bounds = next.bounds ? { ...next.bounds } : undefined;
  }
  syncRecord(target.pages, next.pages);
  syncArray(target.tail, next.tail);
  if (preserveRevision) {
    if (next.revision === undefined) delete target.revision;
    else target.revision = next.revision;
  } else {
    // Readers that untrack window traversal subscribe to `transcript.revision`.
    target.revision = Math.max(target.revision ?? 0, next.revision ?? 0) + 1;
  }
}

/** Replaces materialized transcript messages and their tool-call index in place on a draft. */
export function replaceTranscriptMessages(
  draft: Pick<AppState, "messages" | "transcriptToolCallRows">,
  messages: Message[],
): void {
  syncArray(draft.messages, messages);
  syncRecord(draft.transcriptToolCallRows, indexTranscriptToolCallRows(messages));
}
