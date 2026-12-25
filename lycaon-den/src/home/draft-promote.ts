import type { Message } from "../api/types.ts";
import { isCommittedAssistantReply } from "../chat/transcript/presentation/transcript-live-announcement.ts";
import { messageOpensLoadTurn } from "../chat/turnload/turn-load-rows.ts";

/** Determines when a draft project offers Save to folder. */
export type DraftProjectPromoteInput = {
  isDraft: boolean;
  projectHasExchange: boolean;
  dismissed: boolean;
  /** True while a durable save transition is active. */
  promotePending: boolean;
  saveActionVisible: boolean;
};

export type DraftPromoteTurnInput = {
  messages: readonly Message[];
  /** True while the first turn is active. */
  live: boolean;
};

/** The first exchange is a person's prompt and a settled assistant reply; host rows do not count. */
export function draftPromoteFirstTurnComplete(input: DraftPromoteTurnInput): boolean {
  if (input.live) return false;
  return input.messages.some(messageOpensLoadTurn) && input.messages.some(isCommittedAssistantReply);
}

export function shouldShowDraftPromoteBanner(input: DraftProjectPromoteInput): boolean {
  if (input.promotePending || input.saveActionVisible) return false;
  return input.isDraft && input.projectHasExchange && !input.dismissed;
}

export function rememberDraftProjectExchange(
  known: ReadonlySet<string>,
  projectId: string,
): ReadonlySet<string> {
  if (known.has(projectId)) return known;
  return new Set(known).add(projectId);
}
