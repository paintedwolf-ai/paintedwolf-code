import type { CitationVerdict } from "../../api/types.ts";
import { CITATION_VERDICT } from "../../api/vocab.generated.ts";

export const GROUNDING_STATUS_GROUNDED = "Grounded";
export const GROUNDING_STATUS_PARTIAL = "Partial";

export const GROUNDING_SOURCE_PREFIX = "Source:";
export const GROUNDING_SOURCE_AGENT = "Agent citations";
export const GROUNDING_SOURCE_HOST = "Host-added (observed)";
export function groundingHostAddedNote(attemptCount: number): string {
  if (attemptCount > 0) {
    return `Answer kept as-is after ${attemptCount} attempt${attemptCount === 1 ? "" : "s"}; supporting files and pages it looked at were attached automatically.`;
  }
  return "Answer kept as-is; supporting files and pages it looked at were attached automatically.";
}

export const GROUNDING_PROVENANCE_MARK = "↳";

export const GROUNDING_HEADLINE_NO_WORK = "No citations to trace";
export const GROUNDING_HEADLINE_EVIDENCE_OPTIONAL =
  "No sources checked. This message cites none, and none were required.";
export const GROUNDING_HEADLINE_GROUNDED =
  "All citations grounded in captured evidence";
export const GROUNDING_HEADLINE_PARTIAL =
  "Some citations couldn't be traced to evidence";

export function groundingHeadlinePartialWithCheck(checkLabel: string): string {
  return `Some citations couldn't be traced — ${checkLabel}`;
}

export const GROUNDING_PANEL_SCOPE =
  "Grounding traces references to captured evidence. Exact excerpt matches and references that need review are labeled below.";

export const GROUNDING_CITATIONS_SECTION = "Cited evidence";

export function groundingAdvisoryNote(count: number): string {
  return `${count} source mention${count === 1 ? "" : "s"} outside the typed citations — surfaced for review`;
}

export const GROUNDING_VERDICT_MATCHED = "Traced — exact";
export const GROUNDING_VERDICT_TRACED = "Traced — confirm";
export const GROUNDING_VERDICT_UNVERIFIABLE = "Not traced";

export function citationVerdictLabel(
  verdict?: CitationVerdict,
): string | undefined {
  switch (verdict) {
    case CITATION_VERDICT.MATCHED:
      return GROUNDING_VERDICT_MATCHED;
    case CITATION_VERDICT.TRACED:
      return GROUNDING_VERDICT_TRACED;
    case CITATION_VERDICT.UNVERIFIABLE:
      return GROUNDING_VERDICT_UNVERIFIABLE;
    default:
      return undefined;
  }
}
