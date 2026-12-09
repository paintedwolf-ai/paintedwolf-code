import { clickAndCommit } from "../../test/tool-surface-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { disclosureToggle, isDisclosureOpen, expectSameCollapsedFace, rowSpokenLabel, rowVisibleText } from "../../test/transcript-disclosure-fixture.ts";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { render } from "@solidjs/testing-library";
import { ToolPartShell } from "./ToolPartShell.tsx";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import type { CommandActivityStep } from "../../api/types.ts";
import {
  TranscriptViewportProvider,
  createTranscriptViewportController,
} from "../../chat/stream/transcript-viewport.tsx";
import { clearTranscriptEntryMemory } from "../../chat/transcript/presentation/transcript-entry.ts";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";

const part = (toolCallId: string, assistantId = "a1"): ToolPartView => ({
  id: `${assistantId}:${toolCallId}`,
  toolCallId,
  assistantMessageId: assistantId,
  messageId: "m1",
  tool: "read",
  kind: "read",
  status: "completed",
  args: { path: "main.go" },
  output: "package main",
  error: null,
});

let controller: ReturnType<typeof createTranscriptViewportController>;

function step(id: string): CommandActivityStep {
  return { id, command: `run ${id}`, count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Exited 0" };
}

beforeEach(() => {
  controller = createTranscriptViewportController({ sessionId: () => "s1" });
});

afterEach(() => {
  clearTranscriptEntryMemory();
});

describe("ToolPartShell open-state persistence", () => {
  it("preserves HTTP capitalization in the http_request tool label", () => {
    const item = part("tc-http");
    item.tool = "http_request";
    render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={item} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));

  });

  it("shows a running label at the outcome position when no result is available", () => {
    const item = { ...part("tc-running"), status: "running" as const };
    const { getByTestId } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={item} layout="chat" sessionId="s1">body</ToolPartShell>
      </TranscriptViewportProvider>
    ));
    const card = getByTestId("tool-part-card");
    expect(getByTestId("tool-part-completion").textContent).toBe("Running");
    expect(card.querySelector(".den-tool-part-chicklet-main")?.firstElementChild?.classList.contains("den-tool-part-name")).toBe(true);
    expect(rowSpokenLabel(card)).toContain("running");
  });

  it("offers the summary's evidence under an opened activity only when it has a record", () => {
    const withRecord = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={part("tc-evidence")} layout="chat" sessionId="s1" slots={{ evidence: { project_id: "p", record_id: "r" } }}>body</ToolPartShell>
      </TranscriptViewportProvider>
    ));
    clickAndCommit(withRecord.container.querySelector(".den-transcript-disclosure-header")!);
    expect(withRecord.container.querySelector('.den-activity-footer [data-testid="briefing-evidence-link"]')).toBeTruthy();
    withRecord.unmount();

    const without = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={part("tc-no-evidence")} layout="chat" sessionId="s1">body</ToolPartShell>
      </TranscriptViewportProvider>
    ));
    clickAndCommit(without.container.querySelector(".den-transcript-disclosure-header")!);
    expect(without.container.querySelector(".den-activity-footer")).toBeNull();
  });

  it("starts closed for a fresh chicklet", () => {
    const { container } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={part("tc-fresh")} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    expect(isDisclosureOpen(container.querySelector<HTMLElement>("[data-transcript-disclosure]"))).toBe(
      false,
    );
  });

  it("shows a command activity's step count on its outcome and its subject only in the spoken label", () => {
    const item = part("tc-steps");
    item.tool = "command";
    item.commandActivity = {
      fact: {
        id: "fact-1",
        group: "Exploring project files", headline_tier: 1,
        phase: "inspect",
        label: "Read source",
        subject: "source.rs",
        state: "completed",
        outcome: "Exited 0",
        status_code: 0,
        execution_ids: [],
        spans: [],
        steps: [step("s1"), step("s2")],
      },
      calls: [],
      members: [],
      receiptScopes: [],
    };
    const { getByTestId } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={item} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    expect(getByTestId("tool-part-completion").textContent).toBe("Exited 0 · 2 steps");
    expect(rowVisibleText(getByTestId("tool-part-card"))).not.toContain("source.rs");
    expect(rowSpokenLabel(getByTestId("tool-part-card"))).toContain("source.rs");
  });

  it("renders rowTarget between name and outcome without duplicating it in the spoken label", () => {
    const item = { ...part("tc-target"), tool: "command", title: "swift test" };
    const { getByTestId } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={item} layout="chat" sessionId="s1" name="Run process" rowTarget="swift test" outcome="Exited 0">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    const card = getByTestId("tool-part-card");
    const main = card.querySelector(".den-tool-part-chicklet-main")!;
    expect([...main.children].map((el) => el.className)).toEqual([
      "den-tool-part-name",
      "den-tool-part-target",
      "den-tool-part-outcome",
    ]);
    expect(getByTestId("tool-part-target").textContent).toBe("swift test");
    const spoken = rowSpokenLabel(card);
    expect(spoken).toContain("swift test");
    expect(spoken.split("swift test").length - 1).toBe(1);
  });

  it("shows output reads instead of steps on the outcome when reads are folded", () => {
    const item = part("tc-reads");
    item.tool = "command";
    item.commandActivity = {
      fact: {
        id: "fact-2",
        group: "Running programs", headline_tier: 1,
        phase: "execute",
        label: "Run process",
        subject: "server",
        state: "running",
        outcome: "Running",
        execution_ids: [],
        spans: [],
        job_handle: "job-1",
        steps: [step("s1"), step("s2")],
      },
      calls: [],
      members: [],
      receiptScopes: [],
      outputReads: 3,
    };
    const { getByTestId } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={item} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    expect(getByTestId("tool-part-completion").textContent).toBe("Running · 3 output reads");
  });

  it("projects invocation identity onto the card", () => {
    const item = part("tc-receipt");
    item.invocation = {
      id: "inv-1",
      tool: "read",
      tool_call_id: "tc-receipt",
      contract_digest: "contract",
      args_digest: "args",
      owner: "filesystem",
      lifecycle: "read_only",
      reversibility: "reversible",
      evidence_policy: "result",
      recovery_policy: "none",
      status: "completed",
      invoked: true,
      evidence: { kind: "result" },
      started_at: "2026-08-13T00:00:00Z",
    };
    const { container } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={item} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    const card = container.querySelector<HTMLElement>("[data-transcript-disclosure]");
    expect(card?.getAttribute("data-invocation-owner")).toBe("filesystem");
    expect(card?.getAttribute("data-invocation-lifecycle")).toBe("read_only");
    expect(card?.getAttribute("data-invocation-status")).toBe("completed");
  });

  it("reopens on remount after the user expanded it", () => {
    const first = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={part("tc-recover")} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    const firstDetails = first.container.querySelector<HTMLElement>("[data-transcript-disclosure]")!;
    clickAndCommit(disclosureToggle(firstDetails));
    expect(isDisclosureOpen(firstDetails)).toBe(true);
    expect(controller.disclosures.isOpen(transcriptDisclosureKey.tool("a1:tc-recover"))).toBe(true);

    // Open state follows the stable key across remounts.
    const second = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={part("tc-recover")} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    expect(
      isDisclosureOpen(second.container.querySelector<HTMLElement>("[data-transcript-disclosure]")),
    ).toBe(true);
  });

  it("stays closed on mount when the key was never expanded", () => {
    controller.disclosures.setUserOpen(transcriptDisclosureKey.tool("tc-unrelated"), true);
    const { container } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={part("tc-closed")} layout="chat" sessionId="s1">
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    expect(isDisclosureOpen(container.querySelector<HTMLElement>("[data-transcript-disclosure]"))).toBe(
      false,
    );
  });

  it("defers background process output preparation until expanded", () => {
    const item = part("tc-bg-lazy");
    item.process = { handle: "proc-lazy-1", running: true };
    let fetched = 0;
    const client = stubClient({
      getSessionBackgroundProcessOutput: async () => {
        fetched += 1;
        return { process_id: "proc-lazy-1", running: true, chunks: [] };
      },
    });
    const { container } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ToolPartShell part={item} layout="chat" sessionId="s1" client={client}>
          body
        </ToolPartShell>
      </TranscriptViewportProvider>
    ));
    const card = container.querySelector<HTMLElement>("[data-transcript-disclosure]")!;
    expect(isDisclosureOpen(card)).toBe(false);
    expect(fetched).toBe(0);

    clickAndCommit(disclosureToggle(card));
    expect(isDisclosureOpen(card)).toBe(true);
    expect(fetched).toBe(1);
  });
});

describe("ToolPartShell under the WebKitGTK AT-SPI workaround", () => {
  it("shows the same collapsed card", async () => {
    await expectSameCollapsedFace(() => {
      const view = render(() => (
        <TranscriptViewportProvider value={controller}>
          <ToolPartShell part={part("tc-parity")} layout="chat" sessionId="s1">body</ToolPartShell>
        </TranscriptViewportProvider>
      ));
      return { card: () => view.container.firstElementChild, unmount: view.unmount };
    });
  });
});
