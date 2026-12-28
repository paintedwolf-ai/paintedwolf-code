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
import { TOOL_ACTION_LABELS } from "../../chat/tool/tool-presentation.generated.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { ActionCard } from "../action/ActionCard.tsx";
import { ToolPartShell } from "./ToolPartShell.tsx";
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

  it("isolates remounted disclosure state across distinct span keys and independent ToolPartShell mounts", () => {
    const store = createTranscriptDisclosureStore();
    const entries = [
      { kind: "tool" as const, part: makeCommandPart("iso-1", "call-iso-1", "cmd-iso", []) },
    ];

    const first = render(() => (
      <TranscriptDisclosureProvider value={store}>
        <ActivitySpanCardView
          label="SpanA"
          disclosureKey={transcriptDisclosureKey.tool("span:iso-a")}
          entries={entries}
          sessionId="sess-iso"
          renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
        />
        <ActivitySpanCardView
          label="SpanB"
          disclosureKey={transcriptDisclosureKey.tool("span:iso-b")}
          entries={entries}
          sessionId="sess-iso"
          renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
        />
      </TranscriptDisclosureProvider>
    ));
    const cards = first.container.querySelectorAll('[data-testid="activity-span-card"]');
    expect(cards.length).toBe(2);
    clickAndCommit(disclosureToggle(cards[0]!));
    expect(isDisclosureOpen(cards[0]!)).toBe(true);
    expect(isDisclosureOpen(cards[1]!)).toBe(false);
    first.unmount();

    const remount = render(() => (
      <TranscriptDisclosureProvider value={store}>
        <ActivitySpanCardView
          label="SpanA"
          disclosureKey={transcriptDisclosureKey.tool("span:iso-a")}
          entries={entries}
          sessionId="sess-iso"
          renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
        />
        <ActivitySpanCardView
          label="SpanB"
          disclosureKey={transcriptDisclosureKey.tool("span:iso-b")}
          entries={entries}
          sessionId="sess-iso"
          renderToolEntry={(part) => <div data-tool-part-id={part().id}>{part().id}</div>}
        />
      </TranscriptDisclosureProvider>
    ));
    const remountCards = remount.container.querySelectorAll('[data-testid="activity-span-card"]');
    expect(isDisclosureOpen(remountCards[0]!)).toBe(true);
    expect(isDisclosureOpen(remountCards[1]!)).toBe(false);
    remount.unmount();

    // Independent ToolPartShell remount isolation without an ActivitySpanCard wrapper.
    const shellStore = createTranscriptDisclosureStore();
    const shellPartA: ToolPartView = {
      id: "shell-iso-a",
      toolCallId: "call-shell-a",
      assistantMessageId: "asst-1",
      messageId: "msg-1",
      tool: "custom_probe_tool",
      kind: "generic",
      status: "completed",
      args: {},
      output: "ok-a",
    };
    const shellPartB: ToolPartView = {
      ...shellPartA,
      id: "shell-iso-b",
      toolCallId: "call-shell-b",
    };
    const shellFirst = render(() => (
      <TranscriptDisclosureProvider value={shellStore}>
        <ToolPartShell part={shellPartA} sessionId="sess-iso" testId="shell-a">
          <div>body-a</div>
        </ToolPartShell>
        <ToolPartShell part={shellPartB} sessionId="sess-iso" testId="shell-b">
          <div>body-b</div>
        </ToolPartShell>
      </TranscriptDisclosureProvider>
    ));
    const elA = shellFirst.getByTestId("shell-a");
    const elB = shellFirst.getByTestId("shell-b");
    clickAndCommit(disclosureToggle(elA));
    expect(isDisclosureOpen(elA)).toBe(true);
    expect(isDisclosureOpen(elB)).toBe(false);
    shellFirst.unmount();

    const shellRemount = render(() => (
      <TranscriptDisclosureProvider value={shellStore}>
        <ToolPartShell part={shellPartA} sessionId="sess-iso" testId="shell-a">
          <div>body-a</div>
        </ToolPartShell>
        <ToolPartShell part={shellPartB} sessionId="sess-iso" testId="shell-b">
          <div>body-b</div>
        </ToolPartShell>
      </TranscriptDisclosureProvider>
    ));
    expect(isDisclosureOpen(shellRemount.getByTestId("shell-a"))).toBe(true);
    expect(isDisclosureOpen(shellRemount.getByTestId("shell-b"))).toBe(false);
    shellRemount.unmount();
  });

  it("distinguishes catalog-mapped and fallback accessible labels on ToolPartShell", () => {
    const catalogEntry = Object.entries(TOOL_ACTION_LABELS)[0]!;
    const [catalogTool, catalogLabel] = catalogEntry;
    const catalogPart: ToolPartView = {
      id: "shell-cat",
      toolCallId: "call-cat",
      assistantMessageId: "asst-1",
      messageId: "msg-1",
      tool: catalogTool,
      kind: "generic",
      status: "completed",
      args: {},
      output: "ok",
    };
    const fallbackPart: ToolPartView = {
      ...catalogPart,
      id: "shell-fb",
      toolCallId: "call-fb",
      tool: "unlisted_custom_probe",
    };

    const view = render(() => (
      <>
        <ToolPartShell part={catalogPart} sessionId="sess-lbl" testId="shell-cat">
          <div>cat</div>
        </ToolPartShell>
        <ToolPartShell part={fallbackPart} sessionId="sess-lbl" testId="shell-fb">
          <div>fb</div>
        </ToolPartShell>
      </>
    ));
    const catBtn = disclosureToggle(view.getByTestId("shell-cat"));
    const fbBtn = disclosureToggle(view.getByTestId("shell-fb"));
    expect(catBtn.getAttribute("aria-label")?.startsWith(catalogLabel)).toBe(true);
    const fbAria = fbBtn.getAttribute("aria-label") ?? "";
    expect(fbAria.length).toBeGreaterThan(0);
    expect(fbAria).not.toContain("unlisted_custom_probe");
    expect(fbAria.toLowerCase()).toContain("unlisted custom probe");
  });

  it("fetches and renders actual execution receipt output when opened on ActionCard", async () => {
    const getCommandProgramReceipt = vi.fn().mockResolvedValue({
      executions: [
        {
          execution_id: "exec-dec-1",
          state: "completed",
          status_code: 0,
          outputs: [
            {
              stream: "stdout",
              ref: "ref-dec-1",
              size_bytes: 22,
              complete: true,
              redacted: false,
              preview: "verified-receipt-line\n",
              preview_truncated: false,
              line_count: 1,
            },
          ],
        },
      ],
    });
    const client = stubClient({ getCommandProgramReceipt });
    const receiptPart: ToolPartView = {
      id: "act-receipt-1",
      toolCallId: "call-receipt-1",
      assistantMessageId: "asst-1",
      messageId: "msg-1",
      tool: "shell_exec",
      kind: "command",
      status: "completed",
      args: { command: "echo verified" },
      output: "",
    };
    const receiptAction: ActionDescriptor = {
      label: "Command",
      status: "done",
      ran: { text: "echo verified", noun: "command" },
      facts: [{ kind: "result", outcome: "completed" }],
      links: [],
      row: ["result"],
      preview: { kind: "output", receipts: [{ program_id: "prog-dec-1", activity_id: "act-dec-1" }] },
    };

    const view = render(() => (
      <ActionCard part={receiptPart} action={receiptAction} sessionId="sess-rec" client={client} />
    ));
    const card = view.getByTestId("action-card");
    clickAndCommit(disclosureToggle(card));
    await waitFor(() => expect(getCommandProgramReceipt).toHaveBeenCalledWith("sess-rec", "prog-dec-1", expect.anything()));
    await waitFor(() => expect(view.container.textContent).toContain("verified-receipt-line"));
  });
});
