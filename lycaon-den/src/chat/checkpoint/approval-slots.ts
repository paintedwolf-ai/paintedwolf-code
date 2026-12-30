import type { ApprovalOption, ApprovalOptionRung } from "../../api/types.ts";

// A secret card's Send redacted row follows the four slots and has no digit.
const SLOT_BY_RUNG: Partial<Record<ApprovalOptionRung, number>> = {
  once: 1,
  unchanged: 1,
  tracked: 1,
  day: 2,
  chat: 3,
  project: 4,
  device: 4,
};

function rungSlot(option: Pick<ApprovalOption, "rung" | "group">): number | undefined {
  if (option.group?.trim()) return undefined;
  return SLOT_BY_RUNG[option.rung];
}

/**
 * Assigns keyboard slot digits once across the whole approval card so the menu
 * and keyboard handler share one mapping and each digit belongs to at most one
 * option. When two ungrouped options share a rung digit, the recommended option
 * keeps the digit and the other receives none.
 */
export function assignApprovalSlots(
  options: readonly ApprovalOption[],
  recommendedId?: string,
): ReadonlyMap<string, number> {
  const slots = new Map<string, number>();
  const claimed = new Set<number>();

  if (recommendedId) {
    const recommended = options.find((option) => option.id === recommendedId);
    if (recommended) {
      const slot = rungSlot(recommended);
      if (slot !== undefined) {
        slots.set(recommended.id, slot);
        claimed.add(slot);
      }
    }
  }

  for (const option of options) {
    if (slots.has(option.id)) continue;
    const slot = rungSlot(option);
    if (slot === undefined || claimed.has(slot)) continue;
    slots.set(option.id, slot);
    claimed.add(slot);
  }

  return slots;
}

/** The enabled option assigned to a slot digit from a card's computed slot map. */
export function optionForAssignedSlot(
  options: readonly ApprovalOption[],
  slots: ReadonlyMap<string, number>,
  slot: number,
): ApprovalOption | undefined {
  return options.find((option) => slots.get(option.id) === slot && !option.disabled);
}
