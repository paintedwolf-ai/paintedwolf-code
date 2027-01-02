import { describe, expect, it } from "vitest";
import type { Message, BlueprintMeta } from "../../../api/types.ts";
import { messagesToTranscriptItems } from "./transcript-items.ts";
import { buildTranscriptOrder, sortItemsInOrder } from "./transcript-item-order.ts";
import { createTranscriptDisplayProjector, sameTranscriptItem } from "./transcript-display-projection.ts";
import { blueprintCardViewFromMeta } from "../../../blueprint/blueprint-card-view.ts";

function planMessage(
  id: string,
  ord: number,
  status: BlueprintMeta["status"],
  seq = ord,
): Message {
  const meta: BlueprintMeta = {
    blueprint_path: "plan-1",
    revision: 1,
    revision_key: `rev-${status}`,
    status,
    phase: status === "approved" ? "approved" : "ready",
    phase_label: status === "approved" ? "Building…" : "Ready for review",
    blueprint_title: "Release plan",
    can_approve: status === "awaiting_approval",
    collapsed: status === "approved",
    show_actions: status === "awaiting_approval",
  };
  return {
    id,
    ord,
    seq,
    role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
    kind: "blueprint",
    content: `# Plan\n\nStep for ${status}`,
    visibility: "transcript",
    blueprint: meta,
    created_at: "t",
  };
}

describe("plan card invariant", () => {
  it("holds ord position across lifecycle patches", () => {
    const beforeMsg: Message = {
      id: "m-before",
      ord: 12,
      seq: 12,
      role: "user",
      origin: "user",
      authority: "user",
      trust_tier: "trusted",
      content: "before",
      created_at: "t",
    };
    const afterMsg: Message = {
      id: "m-after",
      ord: 14,
      seq: 14,
      role: "assistant",
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      content: "after",
      created_at: "t",
    };
    const proposed = planMessage("m-plan", 13, "proposed");
    const awaiting = planMessage("m-plan", 13, "awaiting_approval", 14);
    const approved = planMessage("m-plan", 13, "approved", 15);
    const revised = planMessage("m-plan", 13, "revised", 16);

    const baseline = createTranscriptDisplayProjector()([beforeMsg, proposed, afterMsg], undefined)[0]!;
    expect(baseline.map((i) => i.key)).toEqual(["m-before", "m-plan", "m-after"]);
    const baselineIndex = baseline.findIndex((i) => i.kind === "blueprint_card");
    expect(baselineIndex).toBe(1);

    for (const patch of [awaiting, approved, revised]) {
      const items = createTranscriptDisplayProjector()([beforeMsg, patch, afterMsg], undefined)[0]!;
      const cards = items.filter((i) => i.kind === "blueprint_card");
      expect(cards).toHaveLength(1);
      expect(cards[0]!.key).toBe("m-plan");
      expect(items.findIndex((i) => i.kind === "blueprint_card")).toBe(baselineIndex);
      expect(items.map((i) => i.key)).toEqual(["m-before", "m-plan", "m-after"]);
      const sorted = sortItemsInOrder(
        messagesToTranscriptItems([beforeMsg, patch, afterMsg]),
        buildTranscriptOrder([beforeMsg, patch, afterMsg]),
      );
      expect(sorted.findIndex((i) => i.kind === "blueprint_card")).toBe(baselineIndex);
    }
  });

  it("patches content without changing key or ord", () => {
    const before = planMessage("m-plan", 5, "proposed");
    const after = planMessage("m-plan", 5, "awaiting_approval", 99);
    const beforeItems = messagesToTranscriptItems([before]);
    const afterItems = messagesToTranscriptItems([after]);
    expect(beforeItems[0]!.key).toBe(afterItems[0]!.key);
    expect(sameTranscriptItem(beforeItems[0]!, afterItems[0]!)).toBe(false);
    expect(blueprintCardViewFromMeta(after.blueprint!).phase).toBe("ready");
  });
});
