import type { DraftStatus, Message } from "../../../api/types.ts";
import {
  isDraftStatus,
  isDraftStatusOpen,
  isDraftStatusSettled,
} from "../../../api/vocab-groups.generated.ts";
import { MESSAGE_KIND, MESSAGE_ROLE } from "../../../api/vocab.generated.ts";

/** The host stamps coordinator draft rows with kind=draft. */
export function isCoordinatorDraftMessage(msg: { kind?: string }): boolean {
  return msg.kind === "draft";
}

/**
 * Den's one definition of an assistant row still open on the draft rail; the
 * transcript gate, the coordinator slot and live announcements import it. The
 * host stamps `live` on every coordinator slot row, and a draft row without a
 * settled status is undecided.
 */
export function isCoordinatorDraftWire(
  msg: Pick<Message, "role" | "draft_status" | "kind">,
): boolean {
  if (msg.role !== MESSAGE_ROLE.ASSISTANT) return false;
  // A status this build does not know is refused rather than read as a live draft.
  if (msg.draft_status !== undefined && !isDraftStatus(msg.draft_status)) return false;
  if (isDraftStatusOpen(msg.draft_status)) return true;
  return msg.draft_status === undefined && isCoordinatorDraftMessage(msg);
}

/** True when a committed mid-run step is a host-stamped draft rail row (prose + tools). */
export function isCoordinatorIntermediateStep(
  msg: Pick<Message, "kind" | "draft_status" | "tool_calls">,
): boolean {
  if (!isDraftStatusSettled(msg.draft_status)) return false;
  if ((msg.tool_calls?.length ?? 0) === 0) return false;
  return msg.kind === MESSAGE_KIND.DRAFT;
}

/** First-line plain-text preview for a collapsed draft. */
export function draftSummaryLine(text: string, maxLen = 120): string {
  const line = (text.split("\n")[0] ?? "").trim().replace(/\s+/g, " ");
  if (line.length <= maxLen) return line;
  return `${line.slice(0, maxLen - 1)}…`;
}

/** Wire-backed draft version metadata for transcript rows. */
export function draftVersionCount(msg: Pick<Message, "draft_version_count">): number {
  const count = msg.draft_version_count ?? 1;
  return count > 0 ? count : 1;
}

/** Prior reject count: `draft_version_count − 1`. */
export function coordinatorDraftPriorCount(
  msg: Pick<Message, "draft_version_count">,
): number {
  return Math.max(0, draftVersionCount(msg) - 1);
}

/** A draft with rejected prior versions; its closed rail shows `Draft versions (X)`. */
export function isCoordinatorDraftVariantB(
  msg: Pick<Message, "draft_version_count">,
): boolean {
  return coordinatorDraftPriorCount(msg) > 0;
}

export function draftWireFields(
  msg: Pick<Message, "draft_version_count" | "draft_status">,
): { draftVersionCount: number; draftStatus?: DraftStatus } {
  return {
    draftVersionCount: draftVersionCount(msg),
    draftStatus: msg.draft_status,
  };
}
