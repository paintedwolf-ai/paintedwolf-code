import { flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render } from "@solidjs/testing-library";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { approvalOptionFixture, toolApprovalFixture } from "../../chat/checkpoint/approval-test-fixtures.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { ApprovalCard } from "./ApprovalCard.tsx";
import { approvalEvidenceRows } from "./approval-evidence.ts";

describe("execution capability approval cards", () => {
  it.each(["process_control", "credential_store", "host_execution"] as const)("uses the existing chat primary action for %s", (kind) => {
    const checkpoint: PendingCheckpoint = {
      checkpointId: "execution-approval", sessionId: "chat", kind: "tool_approval",
      status: "pending", tool_approval: toolApprovalFixture({
        command: "sudo -n /usr/bin/id",
        subject: { kind, title: "Approve execution access", targets: [{ kind, label: "sudo -n /usr/bin/id" }] },
        recommendedOptionId: "execution_chat",
        elevatedEffects: [kind],
        options: [
          approvalOptionFixture(),
          approvalOptionFixture({ id: "execution_chat", kind: "lease", rung: "chat", scope: "chat", title: "Allow for this chat", coverage: "commands using this capability for this chat" }),
        ],
      }),
    };
    const approve = vi.fn();
    const view = render(() => <ApprovalCard projectId="project" checkpoint={checkpoint} onToolApproval={approve} onContentApply={vi.fn()} />);
    const primary = view.getByTestId("approval-approve-primary");
    const elevated = view.getByTestId("approval-elevated-access");
    const expectedLabel = kind === "host_execution" ? "host execution" : kind === "credential_store" ? "OS credential store access" : "process control";
    expect(elevated.getAttribute("data-tip")).toContain(expectedLabel);
    fireEvent.click(view.getByTestId("approval-card-minimize"));
    flush();
    fireEvent.click(view.getByTestId("approval-card-expand"));
    flush();
    expect(primary.textContent).toContain("Allow for this chat");
    fireEvent.click(primary);
    flush();
    expect(approve).toHaveBeenCalledWith("approve", { optionId: "execution_chat" });
  });
  it("names each path rule that a program outside the sandbox is not held to", () => {
    const cited = (rules: string[]) => [
      { gate: "unobserved_channel" as const, key: "boundary.execution", value: "host_execution", source: "host" },
      ...rules.map((value) => ({ gate: "unobserved_channel" as const, key: "boundary.unheld_path_rule", value, source: "rule" })),
    ];
    for (const rules of [[], ["notes.txt", "keys/**"]]) {
      const payload = toolApprovalFixture({ subject: { kind: "host_execution", title: "Host execution", targets: [{ kind: "host_execution", label: "id" }] } });
      const plan = { ...payload.plan, presentation: { ...payload.plan.presentation, cited: cited(rules) } };
      const rows = approvalEvidenceRows(plan, undefined, []).filter((row) => row.label === APPROVALS_COPY.card.details.unheldPathRuleLabel);
      expect(rows.map((row) => row.value)).toEqual(rules);
    }
  });
  it("does not mark a one-time action as saved elevated access", () => {
    const checkpoint: PendingCheckpoint = {
      checkpointId: "once-only", sessionId: "chat", kind: "tool_approval",
      status: "pending", tool_approval: toolApprovalFixture({
        subject: { kind: "host_execution", title: "Host execution", targets: [{ kind: "host_execution", label: "id" }] },
        options: [approvalOptionFixture()],
      }),
    };
    const view = render(() => <ApprovalCard checkpoint={checkpoint} onToolApproval={vi.fn()} onContentApply={vi.fn()} />);
    expect(view.queryByTestId("approval-elevated-access")).toBeNull();
  });
  it("shows signal and identity details for a single process through the existing target list", () => {
    const checkpoint: PendingCheckpoint = {
      checkpointId: "signal-approval", sessionId: "chat", kind: "tool_approval",
      status: "pending", tool_approval: toolApprovalFixture({
        tool: "process_signal", command: "",
        subject: {
          kind: "action_set", title: "Signal host processes",
          targets: [{ kind: "process", label: "Send STOP to worker (PID 42)", details: {
            // The host encodes these args as a Go map, so they arrive in sorted key order.
            args: { executable: "/usr/bin/worker", instance: "42:7", pid: 42, signal: "STOP", uid: 501 },
          } }],
        },
      }),
    };
    const view = render(() => <ApprovalCard projectId="project" checkpoint={checkpoint} onToolApproval={vi.fn()} onContentApply={vi.fn()} />);
    const target = view.getByTestId("approval-target-0");
    expect(target.textContent).toContain("Send STOP to worker (PID 42)");
    expect(target.textContent).toContain("signal: STOP");
    expect(target.textContent).toContain("instance: 42:7");
    expect(target.textContent).toContain("executable: /usr/bin/worker");
  });
});
