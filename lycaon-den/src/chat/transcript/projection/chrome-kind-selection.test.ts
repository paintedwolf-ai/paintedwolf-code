import { describe, expect, it } from "vitest";
import type { Message, MessageKind } from "../../../api/types.ts";
import { messagesToTranscriptItems } from "./transcript-items.ts";

// The compiler keeps this in step with the generated MessageKind union.
const MESSAGE_KINDS = Object.keys({
  workflow_boundary: true,
  progress_complete: true,
  progress_update: true,
  workflow_feedback: true,
  workflow_explain: true,
  draft: true,
  index_warming: true,
  superseded: true,
  blueprint: true,
  agent_note: true,
  completion_report: true,
  iteration_cap_closeout: true,
  host_kick: true,
  coordinator_guidance: true,
  host_nudge: true,
  host_loop_wake: true,
  host_secret_redaction_notice: true,
  user_continuation: true,
  worker_assignment: true,
  worker_decision_answer: true,
} satisfies Record<MessageKind, true>) as MessageKind[];

type ChromePayloads = Pick<Message,
  "workflow_boundary" | "progress_complete" | "progress_update" | "workflow_feedback" |
  "workflow_explain" | "index_warming" | "blueprint">;

const PAYLOADS: { [K in keyof ChromePayloads]-?: { owners: MessageKind[]; value: NonNullable<ChromePayloads[K]> } } = {
  workflow_boundary: { owners: ["workflow_boundary"], value: { event: "started", workflow_id: "wf" } },
  progress_complete: { owners: ["progress_complete"], value: { steps: [] } },
  progress_update: { owners: ["progress_update"], value: { initial: true, steps: [] } },
  workflow_feedback: {
    owners: ["workflow_feedback", "worker_decision_answer"],
    value: { prompt: "Which one?", response_type: "single_choice", options: ["A", "B"] },
  },
  workflow_explain: { owners: ["workflow_explain"], value: { phase_id: "p", summary: "Held", body: "Waiting" } },
  index_warming: { owners: ["index_warming"], value: { trigger: "startup" } },
  blueprint: {
    owners: ["blueprint"],
    value: {
      blueprint_path: ".paintedwolf/blueprints/a.md", revision: 1, revision_key: "r1", status: "draft", phase: "plan",
      phase_label: "Plan", blueprint_title: "A plan", can_approve: false, collapsed: false, show_actions: false,
    },
  },
};

function row(role: "user" | "assistant", kind: MessageKind | undefined, foreignPayloads: boolean): Message {
  const message: Message = {
    id: "m1", ord: 1, role, origin: role === "user" ? "user" : "model", authority: role === "user" ? "user" : "none",
    trust_tier: "trusted", content: "Row text", created_at: "2026-12-07T10:00:00Z", ...(kind ? { kind } : {}),
  };
  if (!foreignPayloads) return message;
  for (const [field, { owners, value }] of Object.entries(PAYLOADS)) {
    if (kind && owners.includes(kind)) continue;
    Object.assign(message, { [field]: value });
  }
  return message;
}

function itemKinds(message: Message): string[] {
  return messagesToTranscriptItems([message], { verboseMode: true }).map((item) => item.kind);
}

describe("chrome selection", () => {
  for (const kind of [undefined, ...MESSAGE_KINDS]) {
    for (const role of ["user", "assistant"] as const) {
      it(`selects a ${role} row of kind ${kind ?? "none"} by its kind alone`, () => {
        expect(itemKinds(row(role, kind, true))).toEqual(itemKinds(row(role, kind, false)));
      });
    }
  }

  it("draws a question row without its typed question as the fallback item", () => {
    for (const kind of PAYLOADS.workflow_feedback.owners) {
      expect(itemKinds(row("user", kind, false))).not.toContain("workflow_feedback");
    }
  });
});
