import { describe, expect, it } from "vitest";
import type { Message, MessageKind } from "../../../api/types.ts";
import { MESSAGE_KIND_DEN_PRESENTATION, type MessageKindPresentation } from "../../../api/message-kinds.generated.ts";
import { allMessageKinds } from "../../../api/enum-registries.ts";
import { messagesToTranscriptItems } from "./transcript-items.ts";
import type { RawTranscriptItem } from "./transcript-item-model.ts";

type DrawnPresentation = Exclude<MessageKindPresentation, "hidden">;

const base = { origin: "host", authority: "system", trust_tier: "trusted", created_at: "2026-01-01T00:00:00Z" } as const;

/**
 * A visible row of `kind` carrying what its declared item draws from. Keyed by
 * Den item, so the type check refuses a presentation that names no item.
 */
const rowsFor: Record<DrawnPresentation, (kind: MessageKind) => Message[]> = {
  user: (kind) => [{ ...base, id: "row", role: "user", kind, content: "Run the watch" }],
  assistant: (kind) => [{ ...base, id: "row", role: "assistant", origin: "model", authority: "none", kind, content: "Answer", draft_status: "committed" }],
  tool: (kind) => [
    { ...base, id: "call", role: "assistant", origin: "model", authority: "none", content: "", tool_calls: [{ id: "c1", name: "read", args: { path: "a.go" } }] },
    { ...base, id: "row", role: "tool", origin: "tool", authority: "none", kind, content: "package a", tool_result: { outcome: "completed", content: "package a", tool: "read", tool_call_id: "c1", assistant_message_id: "call" } },
  ],
  workflow_boundary: (kind) => [{ ...base, id: "row", role: "system", kind, content: "", workflow_boundary: { event: "started", workflow_id: "plan" } }],
  progress_complete: (kind) => [{ ...base, id: "row", role: "system", kind, content: "", progress_complete: { steps: [] } }],
  progress_update: (kind) => [{ ...base, id: "row", role: "system", kind, content: "", progress_update: { initial: true } }],
  workflow_feedback: (kind) => [{ ...base, id: "row", role: "system", kind, content: "Pick one", workflow_feedback: { phase_id: "intake", prompt: "Pick one", response_type: "text" } }],
  workflow_explain: (kind) => [{ ...base, id: "row", role: "system", kind, content: "", workflow_explain: { phase_id: "ingest", summary: "A scan runs first", body: "Why." } }],
  index_warming: (kind) => [{ ...base, id: "row", role: "system", kind, content: "", index_warming: { trigger: "declared_url", tier: "crawl", topic: "docs.example", hosts: ["docs.example"], pages: 1 } }],
  blueprint_card: (kind) => [{
    ...base, id: "row", role: "assistant", kind, content: "# Plan",
    blueprint: {
      blueprint_path: "plan.md", revision: 1, revision_key: "r1", status: "proposed", phase: "ready", phase_label: "Ready",
      blueprint_title: "Plan", can_approve: true, collapsed: false, show_actions: true,
    },
  }],
  host_notice: (kind) => [{ ...base, id: "row", role: "system", kind, host_signal_id: "CODE", content: "Catalog message" }],
};

function drawn(messages: Message[]): RawTranscriptItem[] {
  return messagesToTranscriptItems(messages.map((m) => ({ ...m, visibility: "transcript" as const })), { layout: "chat", verboseMode: true })
    .filter((item) => item.kind !== "turn_load");
}

describe("message kind presentation", () => {
  for (const kind of allMessageKinds()) {
    const presentation = MESSAGE_KIND_DEN_PRESENTATION[kind];
    it(`${kind} draws its declared ${presentation}`, () => {
      if (presentation === "hidden") {
        for (const shape of Object.values(rowsFor)) {
          expect(drawn(shape(kind).filter((row) => row.kind === kind))).toEqual([]);
        }
        return;
      }
      const items = drawn(rowsFor[presentation](kind));
      expect(items.map((item) => item.kind)).not.toContain("fallback");
      expect(items.map((item) => item.kind)).toContain(presentation);
    });
  }

  it("draws a kind this build does not know as the fallback item", () => {
    const items = drawn([{ ...base, id: "row", role: "system", kind: "kind_from_a_newer_host" as MessageKind, content: "text" }]);
    expect(items.map((item) => item.kind)).toEqual(["fallback"]);
  });
});
