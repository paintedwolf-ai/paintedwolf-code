import { cleanup, render, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ActionDescriptor } from "../../api/types.ts";
import { formatActivityCountChip } from "../../chat/tool/activity-span-presentation.ts";
import { TOOL_CONTENT_REVEAL_EVENT, toolPartFindCorpus } from "../../chat/tool/tool-part-find.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import {
  createTranscriptDisclosureStore,
  TranscriptDisclosureProvider,
} from "../../chat/transcript/presentation/disclosure-state.tsx";
import type { ActivitySpanEntry } from "../../chat/transcript/projection/transcript-item-model.ts";
import { closeFind, openFind, registerFindableView, setFindQuery, setPrimaryFindableView } from "../../find/find-controller.ts";
import { listFindRevealHosts } from "../../find/find-reveal.ts";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import { activityFact } from "../../test/command-activity-fixtures.ts";
import { clickAndCommit } from "../../test/tool-surface-fixture.ts";
import { disclosureToggle, isDisclosureOpen } from "../../test/transcript-disclosure-fixture.ts";
import { ActionCard } from "../action/ActionCard.tsx";
import { ActivitySpanCard as ActivitySpanCardView } from "./ActivitySpanCard.tsx";

afterEach(() => {
  closeFind();
  cleanup();
  vi.useRealTimers();
});

function makeCommandPart(
  id: string,
  toolCallId: string,
  subject: string,
  calls: ToolPartView[],
): ToolPartView {
  const fact = activityFact(id, { subject, label: "Command" });
  return {
    id,
    toolCallId,
    assistantMessageId: "asst-1",
    messageId: "msg-1",
    tool: "shell_exec",
    kind: "command",
    status: "completed",
    args: { command: subject },
    output: `output-for-${id}`,
    commandActivity: {
      fact,
      members: [fact],
      calls,
      receiptScopes: [],
    },
  };
}

describe("activity span projections and shell accessibility", () => {
  it("requires strict 1:1 row-to-call correspondence before labelling rows as commands", () => {
    const callA: ToolPartView = {
      id: "raw-a",
      toolCallId: "call-a",
      assistantMessageId: "asst-1",
      messageId: "msg-1",
      tool: "shell_exec",
      kind: "command",
      status: "completed",
      args: { command: "git status && go test" },
      output: "ok",
    };
    const callB: ToolPartView = {
      id: "raw-b",
      toolCallId: "call-b",
      assistantMessageId: "asst-1",
      messageId: "msg-1",
      tool: "shell_exec",
      kind: "command",
      status: "completed",
      args: { command: "go test" },
      output: "ok",
    };

    const oneToOne: ActivitySpanEntry[] = [
      { kind: "tool", part: makeCommandPart("row-a", "call-a", "git status", [callA]) },
      { kind: "tool", part: makeCommandPart("row-b", "call-b", "go test", [callB]) },
    ];
    const splitAndFolded: ActivitySpanEntry[] = [
      { kind: "tool", part: makeCommandPart("row-1", "call-a", "git status", [callA]) },
      { kind: "tool", part: makeCommandPart("row-2", "call-a", "go test", [callA, callB]) },
    ];
    const pureSplit: ActivitySpanEntry[] = [
      { kind: "tool", part: makeCommandPart("row-s1", "call-a", "git status", [callA]) },
      { kind: "tool", part: makeCommandPart("row-s2", "call-a", "go test", [callA]) },
    ];

    expect(formatActivityCountChip(oneToOne, 0, true)).toBe("2 commands");
    expect(formatActivityCountChip(splitAndFolded, 0, true)).toBe("2 actions");
    expect(formatActivityCountChip(pureSplit, 0, true)).toBe("2 actions");
  });

  it("reveals the matched row when two virtualized rows share the same toolCallId", async () => {
    const sharedCall: ToolPartView = {
      id: "raw-shared",
      toolCallId: "call-shared",
      assistantMessageId: "asst-1",
      messageId: "msg-1",
      tool: "shell_exec",
      kind: "command",
      status: "completed",
      args: { command: "cmd-one && cmd-two" },
      output: "ok",
    };
    const rowFirst = makeCommandPart("row-first", "call-shared", "first-subject", [sharedCall]);
    const rowSecond = makeCommandPart("row-second", "call-shared", "needle-second-row", [sharedCall]);
    const filler: ActivitySpanEntry[] = Array.from({ length: 100 }, (_, i) => ({
      kind: "tool" as const,
      part: makeCommandPart(`row-fill-${i}`, `call-fill-${i}`, `filler-${i}`, []),
    }));
    const entries: ActivitySpanEntry[] = [
      { kind: "tool", part: rowFirst },
      { kind: "tool", part: rowSecond },
      ...filler,
    ];

    const view = render(() => (
      <ActivitySpanCardView
        label="Work"
        entries={entries}
        sessionId="sess-dup-reveal"
        renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
      />
    ));

    const card = view.container.querySelector('[data-testid="activity-span-card"]') as HTMLElement;
    clickAndCommit(disclosureToggle(card));
    expect(isDisclosureOpen(card)).toBe(true);

    const revealedIds: string[] = [];
    const attach = (id: string) => {
      const el = view.container.querySelector(`[data-tool-part-id="${id}"]`);
      if (el) el.addEventListener(TOOL_CONTENT_REVEAL_EVENT, () => revealedIds.push(id));
    };
    attach("row-first");
    attach("row-second");

    const unregister = registerFindableView({
      id: "test-span-find",
      rootEl: () => view.container,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("test-span-find");
    try {
      openFind();
      setFindQuery("needle-second-row");

      const host = await waitFor(() => {
        const candidate = listFindRevealHosts().find(
          (h) => h.id.startsWith("virtual-list-find:") && (h.remoteMatches?.().length ?? 0) > 0,
        );
        if (!candidate) throw new Error("waiting for virtual list find match");
        return candidate;
      });

      host.revealRemoteMatch?.(0);
      await waitFor(() => expect(revealedIds.length).toBeGreaterThan(0));
      expect(revealedIds).toEqual(["row-second"]);
    } finally {
      setPrimaryFindableView(null);
      unregister();
    }
  });

  it("includes row_target in the spoken aria-label while preserving visible row target for Task cards", () => {
    const taskPart: ToolPartView = {
      id: "task-row-1",
      toolCallId: "call-task-1",
      assistantMessageId: "asst-1",
      messageId: "msg-1",
      tool: "task",
      kind: "generic",
      status: "completed",
      args: { agent: "auditor", prompt: "verify chmod" },
      output: "done",
    };
    const taskAction: ActionDescriptor = {
      label: "Task",
      status: "done",
      row_target: "auditor",
      ran: { text: "verify chmod", noun: "command" },
      facts: [{ kind: "result", outcome: "completed" }],
      links: [],
      row: ["result"],
    };

    const view = render(() => (
      <ActionCard part={taskPart} action={taskAction} sessionId="sess-1" />
    ));

    const summaryBtn = view.container.querySelector("button") as HTMLButtonElement;
    expect(summaryBtn).not.toBeNull();
    // Visible row target remains rendered.
    expect(summaryBtn.textContent).toContain("auditor");
    // Spoken accessible label independently carries both row_target and ran text.
    const ariaLabel = summaryBtn.getAttribute("aria-label") ?? "";
    expect(ariaLabel).toContain("auditor");
    expect(ariaLabel).toContain("verify chmod");
    // Collapsed find corpus retains both terms.
    const corpus = toolPartFindCorpus(taskPart);
    expect(corpus).toContain("auditor");
    expect(corpus).toContain("verify chmod");
  });

  it("persists shared disclosure state across teardown/remount and activates virtualization above 100 entries", () => {
    const store = createTranscriptDisclosureStore();
    const makeEntries = (n: number): ActivitySpanEntry[] =>
      Array.from({ length: n }, (_, i) => ({
        kind: "tool" as const,
        part: makeCommandPart(`p-${i}`, `c-${i}`, `cmd-${i}`, []),
      }));

    const entries5 = makeEntries(5);
    const first = render(() => (
      <TranscriptDisclosureProvider value={store}>
        <ActivitySpanCardView
          label="Shared"
          disclosureKey={transcriptDisclosureKey.tool("span:shared")}
          entries={entries5}
          sessionId="sess-1"
          renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
        />
      </TranscriptDisclosureProvider>
    ));
    const firstCard = first.container.querySelector('[data-testid="activity-span-card"]')!;
    expect(isDisclosureOpen(firstCard)).toBe(false);
    clickAndCommit(disclosureToggle(firstCard));
    expect(isDisclosureOpen(firstCard)).toBe(true);
    first.unmount();

    const remount = render(() => (
      <TranscriptDisclosureProvider value={store}>
        <ActivitySpanCardView
          label="Shared"
          disclosureKey={transcriptDisclosureKey.tool("span:shared")}
          entries={entries5}
          sessionId="sess-1"
          renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
        />
      </TranscriptDisclosureProvider>
    ));
    const remountCard = remount.container.querySelector('[data-testid="activity-span-card"]')!;
    expect(isDisclosureOpen(remountCard)).toBe(true);
    remount.unmount();

    const exact100 = render(() => (
      <ActivitySpanCardView
        label="Exact100"
        entries={makeEntries(100)}
        sessionId="sess-1"
        renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
      />
    ));
    clickAndCommit(disclosureToggle(exact100.container.querySelector('[data-testid="activity-span-card"]')!));
    expect(exact100.container.querySelectorAll(".den-activity-span-item").length).toBe(100);
    exact100.unmount();

    const over100 = render(() => (
      <ActivitySpanCardView
        label="Over100"
        entries={makeEntries(101)}
        sessionId="sess-1"
        renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
      />
    ));
    clickAndCommit(disclosureToggle(over100.container.querySelector('[data-testid="activity-span-card"]')!));
    const renderedCount = over100.container.querySelectorAll(".den-activity-span-item").length;
    expect(renderedCount).toBeGreaterThan(0);
    expect(renderedCount).toBeLessThan(101);
    over100.unmount();
  });
});
