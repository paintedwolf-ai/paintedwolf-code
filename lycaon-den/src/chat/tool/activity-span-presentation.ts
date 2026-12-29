import { normalizeRepoRelativePath } from "../../api/project-path.ts";
import { isWaitTool } from "../session/wait-target-activity.ts";
import type { ActivitySpanEntry } from "../transcript/projection/transcript-item-model.ts";
import { classifyToolKind, type ToolPartView } from "./tool-part-model.ts";
import { isFormProgramTool } from "./tool-transcript-visibility.ts";
import { TOOL_CARD_KIND } from "./tool-presentation.generated.ts";

export function findMemberByCallId(part: ToolPartView, id: string | undefined): ToolPartView | undefined {
  if (!id) return undefined;
  if (part.toolCallId === id) return part;
  for (const group of [part.commandActivity?.calls, part.foldMembers]) {
    for (const member of group ?? []) {
      const found = findMemberByCallId(member, id);
      if (found) return found;
    }
  }
  return undefined;
}

export function findMatchingActivityToolEntry(
  entries: readonly ActivitySpanEntry[],
  toolCallId: string,
  preferredPath?: string,
): Extract<ActivitySpanEntry, { kind: "tool" }> | undefined {
  const path = normalizeRepoRelativePath(preferredPath ?? "");
  return entries.find(
    (entry): entry is Extract<ActivitySpanEntry, { kind: "tool" }> =>
      entry.kind === "tool" && findMemberByCallId(entry.part, toolCallId) !== undefined &&
      (!path || normalizeRepoRelativePath(entry.part.commandActivity?.fact.subject ?? "") === path),
  );
}

/** Counts in a group section name their unit; a standalone span keeps its multiplier. */
export function formatActivityCountChip(
  entries: readonly ActivitySpanEntry[],
  waitCount: number,
  namedUnits = false,
): string | null {
  const total = entries.length;
  if (waitCount === 0 && !namedUnits) return total > 1 ? `×${total}` : null;
  const nonWaits = entries.filter(
    (entry) => !(entry.kind === "tool" && isWaitTool(entry.part.tool)),
  );
  const waitText = waitCount === 0 ? "" : waitCount === 1 ? "1 wait" : `${waitCount} waits`;
  if (nonWaits.length === 0) return waitText || null;
  const allCommands = nonWaits.every(
    (entry) =>
      entry.kind === "tool" &&
      ((classifyToolKind(entry.part.tool) === TOOL_CARD_KIND.COMMAND && isFormProgramTool(entry.part.tool)) ||
        Boolean(entry.part.commandActivity)),
  );
  // Rows fold and split command calls; only a strict 1:1 mapping of rows to distinct calls counts as commands.
  let oneToOne = allCommands;
  const calls = new Set<string>();
  if (allCommands) {
    for (const entry of nonWaits) {
      if (entry.kind !== "tool") continue;
      const ids = entry.part.commandActivity?.calls.map((call) => call.toolCallId).filter(Boolean) ?? [];
      const rowCallIds = new Set(ids.length > 0 ? ids : [entry.part.toolCallId || entry.part.id]);
      if (rowCallIds.size !== 1) {
        oneToOne = false;
        break;
      }
      const [id] = rowCallIds;
      if (!id || calls.has(id)) {
        oneToOne = false;
        break;
      }
      calls.add(id);
    }
  }
  const count = nonWaits.length;
  if (count <= 1 && waitCount === 0) return null;
  const commands = oneToOne && calls.size === count;
  const unit = commands ? (count === 1 ? "command" : "commands") : count === 1 ? "action" : "actions";
  return waitText ? `${count} ${unit} · ${waitText}` : `${count} ${unit}`;
}
