import type { SourceContributor } from "../../../api/types.ts";
import { isCallerPerson } from "../../../platform/connection/host-identity.ts";
import { SOURCE_CHANGE_ORIGIN } from "../../../api/vocab.generated.ts";

/** Names a person relative to the caller; the wire carries no display name. */
export function personLabel(personId: string): string {
  return isCallerPerson(personId) ? "You" : "Another person";
}

export function sourceContributorLabel(author: SourceContributor): string {
  switch (author.origin) {
    case SOURCE_CHANGE_ORIGIN.USER:
      return personLabel(author.person_id ?? "");
    case SOURCE_CHANGE_ORIGIN.EXTERNAL:
      return "Outside app";
    case SOURCE_CHANGE_ORIGIN.AGENT:
      return `From ${author.actor_label || "an untitled chat"}${author.turn ? ` · turn ${author.turn}` : ""}`;
  }
}
