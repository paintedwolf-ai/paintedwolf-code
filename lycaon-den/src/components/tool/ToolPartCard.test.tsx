import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { describe, expect, it } from "vitest";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import { ToolPartCard } from "./ToolPartCard.tsx";

describe("ToolPartCard", () => {
  it("renders task dispatches as ordinary action cards using the host descriptor", () => {
    const enqueuedTask: ToolPartView = {
      id: "assistant-message:tc-ok",
      toolCallId: "tc-ok",
      assistantMessageId: "assistant-message",
      messageId: "m2",
      tool: "task",
      kind: "generic",
      status: "completed",
      title: "auditor",
      args: {
        name: "auditor",
        agent_type: "repo-researcher",
        brief: { goal: "verify chmod", done_when: ["Return results."] },
      },
      action: {
        label: "Start worker",
        row_target: "auditor",
        status: "done",
        ran: { text: "verify chmod", noun: "brief" },
        facts: [{ kind: "worker", role: "repo-researcher", state: "started" }],
        row: ["worker", "result"],
        links: [{ kind: "input" }, { kind: "output" }],
      },
      output: '{"job_id":"job-1","status":"enqueued"}',
      error: null,
    };
    const { container } = render(() => (
      <ToolPartCard part={enqueuedTask} layout="chat" />
    ));
    const card = container.querySelector('[data-testid="action-card"]');
    expect(card).toBeTruthy();
    expect(card?.textContent).toContain("Start worker");
    expect(card?.textContent).toContain("auditor");
    expect(card?.textContent).toContain("Started");
  });

  it("renders pre-enqueue refused task dispatches as ordinary refused action cards", () => {
    const rejectedTask: ToolPartView = {
      id: "assistant-message:tc-reject",
      toolCallId: "tc-reject",
      assistantMessageId: "assistant-message",
      messageId: "m1",
      tool: "task",
      kind: "generic",
      status: "error",
      title: "auditor",
      args: {
        name: "auditor",
        agent_type: "repo-researcher",
        brief: { goal: "verify chmod" },
      },
      action: {
        label: "Start worker",
        row_target: "auditor",
        status: "error",
        ran: { text: "verify chmod", noun: "brief" },
        facts: [{ kind: "result", outcome: "refused" }],
        row: ["worker", "result"],
        links: [{ kind: "input" }, { kind: "output" }],
      },
      output: "Code: TASK_BRIEF_INCOMPLETE",
      error: "Code: TASK_BRIEF_INCOMPLETE",
    };
    const { container } = render(() => (
      <ToolPartCard part={rejectedTask} layout="chat" />
    ));
    const card = container.querySelector('[data-testid="action-card"]');
    expect(card).toBeTruthy();
    expect(card?.getAttribute("data-status")).toBe("error");
    expect(card?.textContent).toContain("Start worker");
    expect(card?.textContent).toContain("Declined");
  });

  it("renders stored delegate_dispatch rows with Start worker label, worker fact, and preview matching task", () => {
    const legacyDispatch: ToolPartView = {
      id: "assistant-message:tc-legacy",
      toolCallId: "tc-legacy",
      assistantMessageId: "assistant-message",
      messageId: "m3",
      tool: "delegate_dispatch",
      kind: "generic",
      status: "completed",
      title: "legacy-auditor",
      args: {
        name: "legacy-auditor",
        agent_type: "implementer",
        brief: { goal: "Audit legacy imports" },
      },
      action: {
        label: "Start worker",
        row_target: "legacy-auditor",
        status: "done",
        ran: { text: "Audit legacy imports", noun: "brief" },
        facts: [{ kind: "worker", role: "implementer", state: "complete" }],
        row: ["worker", "result"],
        preview: { kind: "output", lines: [{ text: "Audited 14 legacy modules." }] },
        links: [{ kind: "input" }, { kind: "output" }],
      },
      output: "<task/>",
      error: null,
    };
    const { container } = render(() => (
      <ToolPartCard part={legacyDispatch} layout="chat" />
    ));
    const card = container.querySelector('[data-testid="action-card"]');
    expect(card).toBeTruthy();
    expect(card?.textContent).toContain("Start worker");
    expect(card?.textContent).toContain("legacy-auditor");
    expect(card?.textContent).toContain("implementer · Finished");

    const toggle = card?.querySelector<HTMLElement>(".den-transcript-disclosure-header");
    flush(() => toggle?.click());
    expect(card?.textContent).toContain("Audit legacy imports");
    expect(card?.textContent).toContain("Audited 14 legacy modules.");
  });

  it("renders non-task tools as action cards", () => {
    const part: ToolPartView = {
      id: "assistant-message:tc-sum",
      toolCallId: "tc-sum",
      assistantMessageId: "assistant-message",
      messageId: "m4",
      tool: "summarize",
      kind: "generic",
      status: "running",
      title: "What is this repo's purpose…",
      args: { task: "What is this repo's purpose…", paths: ["README.md"] },
    };
    const { container } = render(() => (
      <ToolPartCard part={part} layout="chat" />
    ));
    const card = container.querySelector('[data-testid="action-card"]');
    expect(card?.getAttribute("data-status")).toBe("running");
    expect(card?.textContent).toContain("Summarize");
  });
});
