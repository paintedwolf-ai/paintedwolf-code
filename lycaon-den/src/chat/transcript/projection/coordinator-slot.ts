import type { Message } from "../../../api/types.ts";
import { isDraftStatusDiscarded } from "../../../api/vocab-groups.generated.ts";
import { citationGroundingPresent } from "../../grounding/citation-grounding-model.ts";
import {
  draftWireFields,
  isCoordinatorDraftMessage,
  isCoordinatorDraftVariantB,
  isCoordinatorDraftWire,
  isCoordinatorIntermediateStep,
} from "./draft-model.ts";
import { messageGeneratingTokens } from "./generating-tokens.ts";
import type { TranscriptItem } from "./transcript-item-model.ts";
import { DRAFT_STATUS, MESSAGE_LIVE_STATUS } from "../../../api/vocab.generated.ts";

type CoordinatorDraftItem = Extract<TranscriptItem, { kind: "draft" }>;
type CoordinatorAssistantItem = Extract<TranscriptItem, { kind: "assistant" }>;
type CoordinatorSlotItem = CoordinatorDraftItem | CoordinatorAssistantItem;

function draftTranscriptItem(msg: Message): CoordinatorDraftItem {
  return {
    kind: "draft",
    key: msg.id,
    text: msg.content,
    live: msg.status === MESSAGE_LIVE_STATUS.STREAMING,
    generatingTokens: messageGeneratingTokens(msg),
    ...draftWireFields(msg),
  };
}

/** Grounded or committed final answer — version rail attaches in AssistantChatTurn. */
function acceptedCoordinatorAnswerItem(
  msg: Message,
): CoordinatorAssistantItem | undefined {
  const text = msg.content.trim();
  const hasRetries = isCoordinatorDraftVariantB(msg);
  // Grounding is the host's accept signal; the version rail still attaches on an
  // empty-body commit frame that carries retry history.
  if (citationGroundingPresent(msg.grounding)) {
    if (!text && !hasRetries) return undefined;
    return {
      kind: "assistant",
      key: msg.id,
      text,
      grounding: msg.grounding,
      navigationRefs: msg.navigation_refs,
    };
  }
  if (msg.draft_status === DRAFT_STATUS.COMMITTED && text) {
    return {
      kind: "assistant",
      key: msg.id,
      text,
      grounding: msg.grounding,
      navigationRefs: msg.navigation_refs,
    };
  }
  return undefined;
}

/** A settled attempt the host did not accept keeps its place in the version history. */
function retractedDraftVersionItem(msg: Message): CoordinatorDraftItem | undefined {
  if (!isDraftStatusDiscarded(msg.draft_status)) return undefined;
  if (!msg.content.trim() && !isCoordinatorDraftVariantB(msg)) return undefined;
  return draftTranscriptItem(msg);
}

/**
 * Map one coordinator slot wire row to a draft-rail or accepted-answer transcript
 * item. Returns undefined when the slot has nothing renderable yet.
 */
export function coordinatorSlotItem(msg: Message): CoordinatorSlotItem | undefined {
  if ((isCoordinatorDraftMessage(msg) && isCoordinatorIntermediateStep(msg)) || isCoordinatorDraftWire(msg)) {
    return draftTranscriptItem(msg);
  }
  return acceptedCoordinatorAnswerItem(msg) ?? retractedDraftVersionItem(msg);
}
