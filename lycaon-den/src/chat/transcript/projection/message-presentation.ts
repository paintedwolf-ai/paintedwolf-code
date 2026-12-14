import type { Message, MessageKind } from "../../../api/types.ts";
import {
  MESSAGE_KIND_DEN_PRESENTATION,
  type MessageKindPresentation,
} from "../../../api/message-kinds.generated.ts";
import { MESSAGE_ROLE } from "../../../api/vocab.generated.ts";

/** What Den draws for one row; `fallback` only for a kind this build does not know. */
export type MessagePresentation = MessageKindPresentation | "tool" | "fallback";

/**
 * A kinded row draws its kind's declared presentation; a row without a kind
 * draws by its role.
 */
export function messagePresentation(msg: Pick<Message, "kind" | "role">): MessagePresentation {
  const kind = msg.kind?.trim();
  if (kind) {
    return Object.hasOwn(MESSAGE_KIND_DEN_PRESENTATION, kind)
      ? MESSAGE_KIND_DEN_PRESENTATION[kind as MessageKind]
      : "fallback";
  }
  switch (msg.role) {
    case MESSAGE_ROLE.USER:
    case MESSAGE_ROLE.ASSISTANT:
    case MESSAGE_ROLE.TOOL:
      return msg.role;
    case MESSAGE_ROLE.SYSTEM:
      return "fallback";
    default:
      msg.role satisfies never;
      return "fallback";
  }
}
