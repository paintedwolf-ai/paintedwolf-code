import { describe, expect, it } from "vitest";
import type { ActionDescriptor, ActionFact } from "../../api/types.ts";
import { formatActionRow, formatFact } from "./action-format.ts";

describe("action-format worker facts and outcomes", () => {
  it.each([
    ["started", "Started"],
    ["applied", "Applied"],
    ["queued", "Queued"],
    ["not_applied", "Not applied"],
    ["complete", "Finished"],
    ["partial", "Partly finished"],
    ["failed", "Failed"],
    ["canceled", "Canceled"],
    ["held", "Paused"],
    ["open", "Not landed yet"],
    ["needs_decision", "Needs a decision"],
  ] as const)("formats worker state %s as %s", (state, label) => {
    const withRole: ActionFact = { kind: "worker", role: "implementer", state };
    expect(formatFact(withRole)).toBe(`implementer · ${label}`);

    const withoutRole: ActionFact = { kind: "worker", state };
    expect(formatFact(withoutRole)).toBe(label);
  });

  it("formats cancellation_requested and canceled result outcomes", () => {
    expect(formatFact({ kind: "result", outcome: "cancellation_requested" })).toBe(
      "Cancellation requested",
    );
    expect(formatFact({ kind: "result", outcome: "canceled" })).toBe("Canceled");
    expect(formatFact({ kind: "result", outcome: "answered" })).toBe("Answered");
  });

  it("formats worker action rows with a single outcome fact", () => {
    const started: ActionDescriptor = {
      label: "Start worker",
      row_target: "auditor",
      status: "done",
      ran: { text: "Audit imports", noun: "brief" },
      facts: [{ kind: "worker", role: "implementer", state: "started" }],
      row: ["worker", "result"],
      links: [{ kind: "input" }, { kind: "output" }],
    };
    expect(formatActionRow(started)).toBe("implementer · Started");

    const failed: ActionDescriptor = {
      label: "Start worker",
      row_target: "auditor",
      status: "error",
      ran: { text: "Audit imports", noun: "brief" },
      facts: [{ kind: "worker", role: "implementer", state: "failed" }],
      row: ["worker", "result"],
      links: [{ kind: "input" }, { kind: "output" }],
    };
    expect(formatActionRow(failed)).toBe("implementer · Failed");

    const cancelRequested: ActionDescriptor = {
      label: "Cancel worker",
      row_target: "auditor",
      status: "done",
      ran: { text: "No longer needed", noun: "message" },
      facts: [{ kind: "result", outcome: "cancellation_requested" }],
      row: ["worker", "result"],
      links: [{ kind: "input" }, { kind: "output" }],
    };
    expect(formatActionRow(cancelRequested)).toBe("Cancellation requested");
  });

  it("carries rounded seconds into the next minute without producing 60s", () => {
    expect(formatFact({ kind: "took", duration_ms: 119_600 })).toBe("2m 0s");
    expect(formatFact({ kind: "took", duration_ms: 59_600 })).toBe("1m 0s");
    expect(formatFact({ kind: "took", duration_ms: 125_400 })).toBe("2m 5s");
    expect(formatFact({ kind: "took", duration_ms: 59_400 })).toBe("59 s");
  });
});
