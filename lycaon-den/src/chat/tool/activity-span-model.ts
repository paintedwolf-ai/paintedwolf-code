import { classifyToolKind, isLoopbackTarget } from "./tool-part-model.ts";
import { catalogOwn, presentedToolName } from "./presented-tool-name.ts";
import { ACTIVITY_ROLE_TIERS, TOOL_ACTIVITY_PRESENTATION } from "./tool-presentation.generated.ts";
import type { ToolActivityRole } from "./tool-presentation.generated.ts";
import type { ToolPartView } from "./tool-part-model.ts";
import type { ActivitySpanEntry, RawTranscriptItem } from "../transcript/projection/transcript-item-model.ts";
import { LOCAL_AI_LABEL } from "../turnload/turn-load-rows.ts";
import { TOOL_ACTIVITY_ROLE, TOOL_CARD_KIND } from "./tool-presentation-vocab.ts";

const INDEX_WARMING_ACTIVITY = { headline: "researching", weight: 1, role: "research" as const } as const;
/** A decision row joins its span the way request_tools does: it never names the work. */
const TURN_LOAD_ACTIVITY = { weight: 0, role: "coordination" as const } as const;
const UNKNOWN_TOOL_WEIGHT = 1;

export type ActivityCandidate = {
  entry: ActivitySpanEntry;
  headline: string;
  weight: number;
  role?: ToolActivityRole;
};

export function activitySpanToolParts(
  entries: readonly ActivitySpanEntry[],
): ToolPartView[] {
  const parts: ToolPartView[] = [];
  for (const entry of entries) {
    if (entry.kind === "tool") parts.push(entry.part);
  }
  return parts;
}

export function omitIndexWarmingFromTranscript(
  items: readonly RawTranscriptItem[],
): RawTranscriptItem[] {
  return items.filter((item) => item.kind !== "index_warming");
}

function entryCommandLabel(entry: ActivitySpanEntry): string {
  if (entry.kind === "index_warming") return "index warming";
  if (entry.kind === "turn_load") return LOCAL_AI_LABEL;
  if (classifyToolKind(entry.part.tool) === TOOL_CARD_KIND.SKILL) return "skill";
  return entry.part.commandActivity?.fact.label ?? (entry.part.tool.trim().toLowerCase() || "tool activity");
}

export function activityCandidate(
  item: Extract<RawTranscriptItem, { kind: "tool" | "index_warming" | "turn_load" }>,
): ActivityCandidate {
  if (item.kind === "index_warming") {
    return {
      entry: {
        kind: "index_warming",
        key: item.key,
        meta: item.meta,
        workflowRunId: item.workflowRunId,
      },
      ...INDEX_WARMING_ACTIVITY,
    };
  }
  if (item.kind === "turn_load") {
    const entry: ActivitySpanEntry = { kind: "turn_load", key: item.key, row: item.row };
    return {
      entry,
      headline: entryCommandLabel(entry),
      ...TURN_LOAD_ACTIVITY,
    };
  }
  const entry: ActivitySpanEntry = {
    kind: "tool",
    part: item.part,
    batchOrder: item.batchOrder,
  };
  const toolName = presentedToolName(item.part.tool);
  const presentation = catalogOwn(TOOL_ACTIVITY_PRESENTATION, toolName);

  let headline = presentation?.headline ?? entryCommandLabel(entry);
  const weight = presentation?.weight ?? UNKNOWN_TOOL_WEIGHT;
  const role = presentation?.role;

  if (role === TOOL_ACTIVITY_ROLE.ENDPOINT && isLoopbackTarget(item.part.args)) {
    headline = "testing endpoints";
  }

  return { entry, headline, weight, role };
}

export function activitySpanEntryKey(entry: ActivitySpanEntry): string {
  return entry.kind === "tool" ? entry.part.id : entry.key;
}

/** Resolves the specificity tier for a candidate from its role. */
export function candidateTier(candidate: Pick<ActivityCandidate, "role">): number {
  return candidate.role ? ACTIVITY_ROLE_TIERS[candidate.role] : 0;
}

/** Detects whether an activity run represents a synthesized composite intent. */
export function detectCompositeHeadline(
  run: readonly ActivityCandidate[],
): string | null {
  if (run.length < 2) return null;

  let hasInterfaceTest = false;
  let hasLocalEndpoint = false;
  let hasAutomatedTest = false;
  let hasInspection = false;
  let hasCommand = false;

  for (const candidate of run) {
    if (candidate.role === TOOL_ACTIVITY_ROLE.INTERFACE_TEST) hasInterfaceTest = true;
    if (candidate.headline === "testing endpoints") {
      hasLocalEndpoint = true;
    }
    if (candidate.role === TOOL_ACTIVITY_ROLE.AUTOMATED_TEST) hasAutomatedTest = true;
    if (candidate.role === TOOL_ACTIVITY_ROLE.INSPECTION) hasInspection = true;
    if (candidate.role === TOOL_ACTIVITY_ROLE.COMMAND) hasCommand = true;
  }

  if (
    hasInterfaceTest &&
    (hasLocalEndpoint || hasAutomatedTest || hasCommand || hasInspection)
  ) {
    return "testing the application";
  }

  if (hasAutomatedTest && (hasLocalEndpoint || hasInterfaceTest)) {
    return "testing the application";
  }

  return null;
}

export const HYSTERESIS_MARGIN = 3;

/** Resolves the headline for an activity span run using composite intent and specificity tiers. */
export function activityHeadline(candidates: readonly ActivityCandidate[]): string {
  // Decision rows describe how the work was prepared, never what it was.
  const run = candidates.filter((candidate) => candidate.entry.kind !== "turn_load");
  if (run.length === 0) return "activity";

  const composite = detectCompositeHeadline(run);
  if (composite) {
    return composite;
  }

  const scores = new Map<string, number>();
  let winner = run[0]!.headline;
  let winnerScore = run[0]!.weight;
  let winnerTier = candidateTier(run[0]!);
  scores.set(winner, winnerScore);

  for (let i = 1; i < run.length; i++) {
    const candidate = run[i]!;
    const newScore = (scores.get(candidate.headline) ?? 0) + candidate.weight;
    scores.set(candidate.headline, newScore);

    if (candidate.headline === winner) {
      winnerScore = newScore;
      continue;
    }

    const tier = candidateTier(candidate);

    // Higher-tier winner does not downgrade.
    if (tier < winnerTier) {
      continue;
    }

    // Higher tier promotes immediately with positive weight.
    if (tier > winnerTier) {
      if (candidate.weight > 0) {
        winner = candidate.headline;
        winnerScore = newScore;
        winnerTier = tier;
      }
      continue;
    }

    // Lateral transitions require the hysteresis margin.
    if (newScore >= winnerScore + HYSTERESIS_MARGIN) {
      winner = candidate.headline;
      winnerScore = newScore;
      winnerTier = tier;
    }
  }

  return winner;
}

/** A decision only shows beside the work it decided for; on its own it would be one more card. */
export function runHasWork(run: readonly ActivityCandidate[]): boolean {
  return run.some((candidate) => candidate.entry.kind !== "turn_load");
}
