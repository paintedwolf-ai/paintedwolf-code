import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { activityFact } from "../../test/command-activity-fixtures.ts";
import { createSignal, flush } from "solid-js";
import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import type { ActionDescriptor, BackgroundProcessEvent } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { ACTION_FACT_LABELS, formatActionRow, formatFact } from "../../chat/action/action-format.ts";
import { applyBackgroundProcessEvent, applyBackgroundProcessOutputs, resetBackgroundProcessStoreForTests } from "../../chat/tool/background-process-store.ts";
import { pendingAction } from "../../chat/action/part-action.ts";
import { retiredToolNames } from "../../chat/tool/tool-catalog-tools.ts";
import { searchToolPart, toolPartFindCorpus } from "../../chat/tool/tool-part-find.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import type { CardAction } from "../../chat/action/action-merge.ts";
import { NetworkActionContext } from "../../chat/network-action-context.ts";
import { invalidateSourceHistory } from "../../files/source/source-invalidation.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { briefingRecordLinks } from "../../briefing/briefing-evidence.ts";
import { ActionCard } from "./ActionCard.tsx";

function part(): ToolPartView {
  return { id: "row", toolCallId: "call", assistantMessageId: "a", messageId: "m", tool: "terminal_close", kind: "generic", status: "completed", args: { id: "t" }, output: "{}" };
}

const descriptor: ActionDescriptor = {
  label: "Terminal session",
  status: "done",
  ran: { text: "python3 game.py", noun: "command" },
  facts: [
    { kind: "result", outcome: "completed" },
    { kind: "took", duration_ms: 38_000 },
    { kind: "steps", count: 4, unit: "actions", sequence: ["open", "send", "send", "close"] },
    { kind: "stopped_by", by: "host_stop", code: "TERMINAL_IDLE" },
  ],
  row: ["result", "steps"],
  preview: { kind: "output", lines: [{ text: " X | O | X " }, { text: "It's a draw!" }] },
  links: [{ kind: "input" }, { kind: "output" }],
  opener: { kind: "running" },
};

function open(container: HTMLElement) {
  fireEvent.click(container.querySelector('[data-testid="action-card"] > button')!);
  flush();
}

describe("ActionCard", () => {
  it("states the descriptor's label and row outcome in the row", () => {
    const { container } = render(() => <ActionCard part={part()} action={descriptor} />);
    const row = container.querySelector('[data-testid="action-card"] > button')!;
    expect(row.textContent).toContain(descriptor.label);
    expect(row.textContent).toContain(formatActionRow(descriptor));
    expect(row.querySelector('[data-testid="tool-part-target"]')).toBeNull();
    expect(container.querySelector('[data-testid="action-card"]')?.getAttribute("data-status")).toBe("done");
  });

  it("draws row_target between the label and outcome without repeating it in the spoken label", () => {
    const processDescriptor: ActionDescriptor = {
      ...descriptor,
      label: "Run process",
      row_target: "swift test --filter AuthTests",
      ran: { text: "/usr/bin/swift test --filter AuthTests", noun: "command" },
      row: ["result"],
    };
    const { container } = render(() => <ActionCard part={part()} action={processDescriptor} />);
    const main = container.querySelector(".den-tool-part-chicklet-main")!;
    const classes = [...main.children].map((child) => child.className);
    expect(classes).toEqual(["den-tool-part-name", "den-tool-part-target", "den-tool-part-outcome"]);
    expect(main.querySelector('[data-testid="tool-part-target"]')?.textContent).toBe("swift test --filter AuthTests");
    const button = container.querySelector('[data-testid="action-card"] > button')!;
    const spoken = button.getAttribute("aria-label") ?? "";
    expect(spoken).toContain("/usr/bin/swift test --filter AuthTests");
    expect(spoken.split("swift test --filter AuthTests").length - 1).toBe(1);
  });

  it("keeps screened secret references in row_target without exposing secret values", () => {
    const ref = "{{paintedwolf-secret:123e4567-e89b-42d3-a456-426614174000}}";
    const processDescriptor: ActionDescriptor = {
      ...descriptor,
      label: "Run process",
      row_target: `curl -H 'Authorization: ${ref}' https://example.test`,
      ran: { text: `curl -H 'Authorization: ${ref}' https://example.test`, noun: "command" },
      row: ["result"],
    };
    const { container } = render(() => <ActionCard part={part()} action={processDescriptor} />);
    const row = container.querySelector('[data-testid="action-card"] > button')!;
    expect(row.querySelector('[data-testid="tool-part-target"]')?.textContent).toContain(ref);
    expect(row.getAttribute("aria-label")).toContain(ref);
    expect(row.textContent).not.toContain("super-secret-token");
  });

  it("renders the host outcome for the exact background handle", () => {
    const sessionId = "action-process-settlement";
    const job = { ...part(), status: "running" as const, process: { handle: "p1", running: true } };
    const action: ActionDescriptor = { ...descriptor, status: "running", facts: [], row: [] };
    const card = render(() => <ActionCard part={job} action={action} sessionId={sessionId} />);
    const shell = card.getByTestId("action-card");
    const exit: BackgroundProcessEvent = { session_id: sessionId, process_id: "p1", stream: "exit", end_offset: 0, running: false, exit_code: 1 };
    applyBackgroundProcessEvent({ ...exit, process_id: "unrelated", activity: { state: "failed", outcome: "Failed · exit 1" } });
    flush();
    expect(shell.getAttribute("data-status")).toBe("running");

    applyBackgroundProcessEvent({ ...exit, activity: { state: "completed", outcome: "Completed · exit 1" } });
    flush();
    expect(shell.getAttribute("data-status")).toBe("done");
    expect(shell.textContent).toContain("Completed · exit 1");

    applyBackgroundProcessOutputs(sessionId, [{ process_id: "p1", chunks: [], running: false, exit_code: 2, activity: { state: "failed", outcome: "Failed · exit 2" } }]);
    flush();
    expect(shell.getAttribute("data-status")).toBe("error");
    expect(shell.textContent).toContain("Failed · exit 2");

    applyBackgroundProcessEvent({ ...exit, termination_reason: "stopped_by_user", activity: { state: "interrupted", outcome: "Interrupted" } });
    flush();
    expect(shell.getAttribute("data-status")).toBe("done");
    expect(shell.textContent).toContain("Stopped by you");

    applyBackgroundProcessEvent({ ...exit, termination_reason: "timed_out", activity: { state: "failed", outcome: "Timed out" } });
    flush();
    expect(shell.getAttribute("data-status")).toBe("error");
    expect(shell.textContent).toContain("Timed out");
    resetBackgroundProcessStoreForTests();
  });

  it("shows incomplete file observation on the row and explains the covered folder in the card", () => {
    const action: ActionDescriptor = {
      ...descriptor,
      facts: [{ kind: "source_observation", source_coverage: [{ folder: "/srv/shared", coverage: "not_observed", reason: "time_budget" }] }],
      row: ["source_observation"],
    };
    const { container } = render(() => <ActionCard part={part()} action={action} />);
    const row = container.querySelector('[data-testid="action-card"] > button')!;
    expect(row.textContent).toContain("File observation incomplete");
    open(container);
    const coverage = container.querySelector('[data-kind="source_observation"] dd');
    expect(coverage?.textContent).toContain("/srv/shared was not observed: the observation ran out of time.");
  });

  it("refreshes a pending command window when its observation settles", async () => {
    const get = vi.fn()
      .mockResolvedValueOnce({ settling: true, coverage: [] })
      .mockResolvedValueOnce({
        settling: false,
        coverage: [{ folder: "/srv/shared", coverage: "not_observed", reason: "io_error" }],
      });
    const client = stubClient({ getProjectSourceCommandObservation: get });
    const action: ActionDescriptor = {
      ...descriptor,
      facts: [{ kind: "source_observation", source_windows: ["window"] }],
      row: [],
      opener: undefined,
    };
    const { container } = render(() => <ActionCard part={part()} action={action} sessionId="chat" projectId="project" client={client} />);
    const row = container.querySelector('[data-testid="action-card"] > button')!;
    expect(row.textContent).not.toContain("File observation incomplete");
    expect(get).toHaveBeenCalledWith("project", "chat", "window", expect.any(AbortSignal));
    invalidateSourceHistory({ projectId: "other" });
    expect(get).toHaveBeenCalledTimes(1);
    invalidateSourceHistory({ projectId: "project" });
    await waitFor(() => expect(row.textContent).toContain("File observation incomplete"));
    invalidateSourceHistory({ projectId: "project" });
    expect(get).toHaveBeenCalledTimes(2);
    open(container);
    expect(container.querySelector('[data-kind="source_observation"] dd')?.textContent).toContain("/srv/shared was not observed");
  });

  it("stops refreshing when the host reports a pruned window", async () => {
    const get = vi.fn().mockRejectedValue(new LycaonApiError("Window pruned", undefined, "not_found"));
    const client = stubClient({ getProjectSourceCommandObservation: get });
    const action: ActionDescriptor = {
      ...descriptor,
      facts: [{ kind: "source_observation", source_windows: ["window"] }],
      row: [],
      opener: undefined,
    };
    const { container } = render(() => <ActionCard part={part()} action={action} sessionId="chat" projectId="project" client={client} />);
    await get.mock.results[0]?.value.catch(() => {});
    invalidateSourceHistory({ projectId: "project" });
    expect(get).toHaveBeenCalledTimes(1);
    expect(container.textContent).not.toContain("File observation incomplete");
  });

  it("opens to what ran, the summary, facts, preview and records, in that order and nothing else", () => {
    const summary = <div data-testid="supplied-summary">supplied summary</div>;
    const evidence = { project_id: "project", record_id: "record" };
    const { container } = render(() => <ActionCard part={part()} action={descriptor} slots={{ summary, evidence }} />);
    open(container);
    const body = container.querySelector('[data-testid="action-card-body"]')!;
    const regions = [...body.children].map((child) => child.getAttribute("data-testid"));
    expect(regions).toEqual(["action-ran", "supplied-summary", "action-facts", "action-preview", "action-links"]);
    const facts = [...body.querySelectorAll('[data-testid="action-facts"] > div')];
    expect(facts.map((row) => row.querySelector("dt")?.textContent)).toEqual(descriptor.facts.map((fact) => ACTION_FACT_LABELS[fact.kind]));
    expect(facts.map((row) => row.querySelector("dd")?.textContent)).toEqual(descriptor.facts.map(formatFact));
    expect(facts.at(-1)?.getAttribute("data-tone")).toBe("danger");
    const links = [...body.querySelectorAll('[data-testid="action-links"] > *')].map((node) => node.getAttribute("data-testid") ?? node.querySelector("[data-testid]")?.getAttribute("data-testid"));
    expect(links).toEqual(["action-link-input", "action-link-output", "briefing-evidence-link", "action-opener"]);
  });

  it("hands the evidence page the documents its own links open, and only those that exist", () => {
    const withOutput = render(() => <ActionCard part={part()} action={descriptor} projectId="project" slots={{ evidence: { project_id: "project", record_id: "with-output" } }} />);
    open(withOutput.container);
    fireEvent.click(withOutput.getByTestId("briefing-evidence-link"));
    expect(briefingRecordLinks("with-output").map((link) => [link.label, link.document.pane])).toEqual([["Input", "action:row:input"], ["Output", "action:row:output"]]);
    withOutput.unmount();

    const silent = { ...part(), output: undefined };
    const withoutOutput = render(() => <ActionCard part={silent} action={descriptor} projectId="project" slots={{ evidence: { project_id: "project", record_id: "without-output" } }} />);
    open(withoutOutput.container);
    fireEvent.click(withoutOutput.getByTestId("briefing-evidence-link"));
    expect(briefingRecordLinks("without-output").map((link) => link.label)).toEqual(["Input"]);
  });

  it("shows nothing in its body that the descriptor and slots did not supply", () => {
    const { container } = render(() => <ActionCard part={part()} action={descriptor} />);
    open(container);
    const body = container.querySelector('[data-testid="action-card-body"]')!;
    const allowed = [
      descriptor.ran.text,
      ...descriptor.facts.flatMap((fact) => [ACTION_FACT_LABELS[fact.kind], formatFact(fact)]),
      ...(descriptor.preview?.lines ?? []).map((line) => line.text),
    ];
    const visible = [...body.querySelectorAll("code, dt, dd, [data-testid='action-preview'] span")].map((node) => node.textContent ?? "");
    for (const text of visible) expect(allowed).toContain(text);
  });

  it.each([
    { name: "beside the result's words", given: { host_note: "by-host" } },
    { name: "without any words", given: { host_note: "by-host", preview: undefined } },
    { name: "without facts", given: { host_note: "by-host", facts: [], row: [] } },
    { name: "alone", given: { host_note: "by-host", facts: [], row: [], preview: undefined } },
    { name: "not at all when the host says nothing", given: {} },
  ] satisfies { name: string; given: Partial<ActionDescriptor> }[])("shows the host's note in the open card, $name", ({ given }) => {
    const action: ActionDescriptor = { ...descriptor, ...given };
    const { container } = render(() => <ActionCard part={part()} action={action} />);
    expect(container.textContent).not.toContain("by-host");
    open(container);
    expect(container.querySelector('[data-testid="action-host-note"] dd')?.textContent).toBe(action.host_note);
    expect(container.querySelector('[data-testid="action-preview"]')?.textContent ?? "").not.toContain("by-host");
  });

  it("offers to block each allowed host on the network fact, and nothing more", () => {
    const reached = (host: string, decision: "allow" | "deny"): ToolPartView => ({
      ...part(), id: host, toolCallId: host,
      externalAccess: { modes: ["mediated_http"], visibility_summary: "observed",
        endpoints: [{ host, port: 443, transport: "http_connect", visibility: "observed", decision, attempt_count: 1 }] },
      redaction: { spans: [{ field: "tool_result.content", start: 0, length: 6, kind: "secret" }] },
    });
    const blocked = new Set<string>();
    const [, setTick] = createSignal(0);
    const actions = { isBlocked: (host: string) => blocked.has(host), blockHost: async (host: string) => { blocked.add(host); setTick((n) => n + 1); } };
    const network: CardAction = { ...descriptor, facts: [{ kind: "network", hosts: ["a.test", "b.test"], egress: "proxy_only" }], row: ["network"], preview: undefined };
    const { container } = render(() => (
      <NetworkActionContext value={actions}>
        <ActionCard part={{ ...reached("a.test", "allow"), foldMembers: [reached("b.test", "deny")] }} action={network} />
      </NetworkActionContext>
    ));
    open(container);
    const body = container.querySelector('[data-testid="action-card-body"]')!;
    const buttons = [...body.querySelectorAll('[data-testid="action-block-host"]')];
    expect(buttons.map((button) => button.textContent)).toEqual(["Block a.test"]);
    expect(buttons[0]!.closest("[data-kind]")?.getAttribute("data-kind")).toBe("network");
    expect([...body.children].map((child) => child.getAttribute("data-testid"))).toEqual(["action-ran", "action-facts", "action-links"]);
  });

  it("keeps unobserved external access visible with no endpoints, distinct for each egress", () => {
    const unobserved: ToolPartView = {
      ...part(), tool: "command", kind: "command",
      externalAccess: { modes: ["direct_ip"], visibility_summary: "unobserved", direct: { scope: "current_action", actual_destination_visibility: "unobserved" } },
    };
    const shown = (["direct", "local_only", "proxy_only"] as const).map((egress) => {
      const action: CardAction = { ...descriptor, facts: [{ kind: "network", egress }], row: ["network"], preview: undefined };
      const { container, unmount } = render(() => <ActionCard part={unobserved} action={action} />);
      open(container);
      const value = container.querySelector('[data-testid="action-facts"] > [data-kind="network"] dd')?.textContent?.trim() ?? "";
      unmount();
      return value;
    });
    for (const value of shown) expect(value).not.toBe("");
    expect(new Set(shown).size).toBe(shown.length);
  });

  it("shows a live process's own state and Stop in place of its recorded process fact", () => {
    const running: CardAction = { ...descriptor, facts: [{ kind: "process", state: "running", port: 5173 }], row: ["process"] };
    const live: ToolPartView = { ...part(), process: { handle: "job-1", running: true } };
    const { container } = render(() => <ActionCard part={live} action={running} sessionId="s" />);
    open(container);
    const body = container.querySelector('[data-testid="action-card-body"]')!;
    expect(body.querySelector('[data-testid="action-facts"]')).toBeNull();
    expect(body.querySelector('[data-testid="background-process-running"]')?.textContent).toBe("Running · listening on 5173");
    expect(body.querySelector('[data-testid="background-process-stop"]')).not.toBeNull();
    const recorded = render(() => <ActionCard part={live} action={running} />);
    open(recorded.container);
    expect(recorded.container.querySelector('[data-testid="action-process"]')).toBeNull();
    expect(recorded.container.querySelector('[data-testid="action-facts"]')?.textContent).toContain("5173");
  });

  it.each(["activity", "record"])("stops only the live %s job in its owning session", async (source) => {
    const sessionId = "command-stop-" + source;
    const stopBackgroundProcess = vi.fn().mockResolvedValue(undefined);
    // The recorded card prepares its bounded output; keep it pending so only process events drive the control.
    const getSessionBackgroundProcessOutput = vi.fn(() => new Promise<never>(() => {}));
    setLycaonClientForTest(stubClient({ stopBackgroundProcess, getSessionBackgroundProcessOutput }));
    const fact = activityFact("launch", { job_handle: "owned-job", phase: "execute", state: "running" });
    const command: ToolPartView = source === "activity"
      ? { ...part(), commandActivity: { fact, members: [fact], calls: [], receiptScopes: [] } }
      : { ...part(), process: { handle: "owned-job", running: false } };
    const view = render(() => <ActionCard part={command} action={descriptor} sessionId={sessionId} />);
    open(view.container);
    const apply = (id: string, running: boolean) => flush(() => applyBackgroundProcessEvent({
      session_id: sessionId, process_id: id, running, stream: running ? "stdout" : "exit", end_offset: 0,
    }));
    apply("other-job", true);
    expect(view.queryByTestId("background-process-stop")).toBeNull();
    apply("owned-job", true);
    expect(view.getByTestId("background-process-stop").textContent).toBe("Stop");
    try {
      fireEvent.click(view.getByTestId("background-process-stop"));
      await waitFor(() => expect(stopBackgroundProcess).toHaveBeenCalledWith(sessionId, "owned-job"));
      expect(stopBackgroundProcess).toHaveBeenCalledTimes(1);
    } finally {
      setLycaonClientForTest(null);
    }
    apply("owned-job", false);
    expect(view.queryByTestId("background-process-stop")).toBeNull();
    expect(view.getByTestId("background-process-ended")).toBeTruthy();
    resetBackgroundProcessStoreForTests();
  });

  it("offers Stop for a silent job that started after its session hydrated", async () => {
    const sessionId = "command-stop-silent";
    applyBackgroundProcessOutputs(sessionId, []);
    const getSessionBackgroundProcessOutput = vi.fn().mockResolvedValue({ process_id: "silent-job", running: true, chunks: [] });
    setLycaonClientForTest(stubClient({ getSessionBackgroundProcessOutput }));
    const fact = activityFact("launch", { job_handle: "silent-job", phase: "execute", state: "running" });
    const command: ToolPartView = { ...part(), commandActivity: { fact, members: [fact], calls: [], receiptScopes: [] } };
    try {
      const view = render(() => <ActionCard part={command} action={descriptor} sessionId={sessionId} />);
      open(view.container);
      await waitFor(() => expect(view.getByTestId("background-process-stop").textContent).toBe("Stop"));
      expect(getSessionBackgroundProcessOutput).toHaveBeenCalledWith(sessionId, "silent-job");
    } finally {
      setLycaonClientForTest(null);
      resetBackgroundProcessStoreForTests();
    }
  });

  it("draws only a fold's newest capture", () => {
    const capture = (id: string): ToolPartView => ({ ...part(), id, toolCallId: id, tool: "page_snapshot",
      visual: { id, mime: "image/png", source: "capture", caption: `Capture ${id}`, bytes: "iVBORw0KGgo=" } });
    const { container } = render(() => <ActionCard part={{ ...capture("one"), foldMembers: [capture("two"), part()] }} action={descriptor} sessionId="s" />);
    open(container);
    const shown = [...container.querySelectorAll('[data-testid="action-card-body"] [data-testid="transcript-visual-artifact"]')];
    expect(shown.map((node) => node.getAttribute("data-artifact-id"))).toEqual(["two"]);
  });

  it("opens a file destination through the project's paths", () => {
    const { container } = render(() => <ActionCard part={part()} action={{ ...descriptor, opener: { kind: "file", path: "@other/src" } }} projectId="p" />);
    open(container);
    const opener = container.querySelector('[data-testid="action-opener"]')!;
    expect(opener.querySelector('[data-testid="source-path-link"]')?.textContent).toBe("Open in Files");
  });

  it("keeps its record links mounted when the same descriptor arrives as a new object", () => {
    const [current, setCurrent] = createSignal<CardAction>(descriptor);
    const { container } = render(() => <ActionCard part={part()} action={current()} projectId="p" />);
    open(container);
    const output = container.querySelector('[data-testid="action-link-output"]');
    const opener = container.querySelector('[data-testid="action-opener"]');
    expect(output).not.toBeNull();
    expect(opener).not.toBeNull();
    setCurrent(structuredClone(descriptor));
    flush();
    expect(container.querySelector('[data-testid="action-link-output"]')).toBe(output);
    expect(container.querySelector('[data-testid="action-opener"]')).toBe(opener);
  });

  it("ends its links with the opener and attaches the output to chat when dragged", () => {
    const { container } = render(() => <ActionCard part={part()} action={descriptor} projectId="p" sessionId="s" />);
    open(container);
    const links = [...container.querySelectorAll('[data-testid="action-links"] [data-testid]')].map((node) => node.getAttribute("data-testid"));
    expect(links).toEqual(["action-link-input", "action-link-output", "action-opener"]);
    expect(container.querySelector('[data-testid="action-links"]')?.getAttribute("draggable")).toBe("true");
  });

  it("names a fold's further targets beside what ran", () => {
    const { container } = render(() => <ActionCard part={part()} action={{ ...descriptor, more: 2 }} />);
    open(container);
    expect(container.querySelector('[data-testid="action-ran"]')?.textContent).toContain("2");
  });

  it("formats every action fact kind and compact row outcome", () => {
    expect(formatFact({ kind: "took", duration_ms: 250 })).toBe("250 ms");
    expect(formatFact({ kind: "took", duration_ms: 125_000 })).toBe("2m 5s");
    expect(formatFact({ kind: "result", outcome: "failed", exit_code: 2 })).toBe("Did not complete · exit 2");
    expect(formatFact({ kind: "result", outcome: "refused" })).toBe("Declined");
    expect(formatFact({ kind: "result", exit_code: 1 })).toBe("Exit 1");
    expect(formatFact({ kind: "result", outcome: "passed", http_status: 200 })).toBe("Passed · 200");
    expect(formatFact({ kind: "result", outcome: "committed", ref: "abc1234" })).toBe("Committed abc1234");
    expect(formatFact({ kind: "changed", created: 1 })).toBe("New file");
    expect(formatFact({ kind: "changed", created: 2, files: 3, added: 10, removed: 4, hunks: 2 })).toBe("2 files new · 3 files · +10 −4 in 2 hunks");
    expect(formatFact({ kind: "found", items: ["read_file", "grep"] })).toBe("read_file · grep");
    expect(formatFact({ kind: "found", high: 1, low: 2 })).toBe("1 high · 2 low");
    expect(formatFact({ kind: "found", count: 3, noun: "matches", files: 2 })).toBe("3 matches in 2 files");
    expect(formatFact({ kind: "steps", count: 3, unit: "calls", failed: 1 })).toBe("3 calls · 1 did not complete");
    expect(formatFact({ kind: "stopped_by", by: "approval", decided_by: "policy", decided_at: "2026-11-16T10:00:00Z" })).toContain("Approved by policy · ");
    expect(formatFact({ kind: "stopped_by", by: "budget" })).toBe("Budget limit");
    expect(formatFact({ kind: "stopped_by", by: "policy", code: "DENY_NET" })).toBe("Policy · DENY_NET");
    expect(formatFact({ kind: "worker", role: "implementer", state: "working" })).toBe("implementer · working");
    expect(formatFact({ kind: "network", egress: "direct" })).toBe("direct");
    expect(formatFact({ kind: "network", hosts: ["a.test"], egress: "direct" })).toBe("a.test · direct");
    expect(formatFact({ kind: "network", egress: "local_only" })).toBe("local only");
    expect(formatFact({ kind: "budget", used: 25, limit: 100 })).toBe("25% of 100");
    expect(formatFact({ kind: "budget", used: 5 })).toBe("5");
    expect(formatFact({ kind: "captured", caption: "Dashboard" })).toBe("Dashboard");
    expect(formatFact({ kind: "containment", mode: "sandbox" })).toBe("sandbox");
    expect(formatFact({ kind: "loaded_by", by: "engine" })).toBe("Local AI");

    expect(formatActionRow({
      ...descriptor,
      facts: [
        { kind: "result", outcome: "failed", exit_code: 1 },
        { kind: "changed", added: 8, removed: 3 },
        { kind: "steps", count: 2, unit: "calls" },
      ],
      row: ["result", "changed", "steps"],
    })).toBe("Exited 1 · +8 −3 · 2 steps");
    expect(formatActionRow({ ...descriptor, status: "running", facts: [], row: [] })).toBe("Running");
  });

  it("renders diff preview locations, signs, and omitted line counts", () => {
    const diffAction: CardAction = {
      ...descriptor,
      preview: {
        kind: "diff",
        lines: [
          { location: "src/app.ts:12", sign: "added", text: "const x = 1;" },
          { sign: "removed", text: "const x = 0;" },
        ],
        lines_omitted: 3,
      },
    };
    const { container } = render(() => <ActionCard part={part()} action={diffAction} />);
    open(container);
    const preview = container.querySelector('[data-testid="action-preview"]');
    expect(preview?.getAttribute("data-kind")).toBe("diff");
    expect(preview?.textContent).toContain("src/app.ts:12");
    expect(preview?.textContent).toContain("+ const x = 1;");
    expect(preview?.textContent).toContain("− const x = 0;");
    expect(preview?.textContent).toContain("3 more");
  });

  it("loads execution receipt output when an output preview names receipt scopes", async () => {
    const getCommandProgramReceipt = vi.fn().mockResolvedValue({
      executions: [
        {
          execution_id: "exec-1",
          state: "completed",
          status_code: 0,
          outputs: [
            {
              stream: "stdout",
              ref: "ref-1",
              size_bytes: 14,
              complete: false,
              redacted: false,
              preview: "line one\nline two\n",
              preview_truncated: true,
              line_count: 10,
            },
          ],
        },
      ],
    });
    const client = stubClient({ getCommandProgramReceipt });
    const receiptAction: CardAction = {
      ...descriptor,
      preview: { kind: "output", receipts: [{ program_id: "prog-1", activity_id: "act-1" }] },
    };
    const { container } = render(() => (
      <ActionCard part={part()} action={receiptAction} sessionId="sess-1" client={client} />
    ));
    open(container);
    await waitFor(() => {
      const text = container.querySelector('[data-testid="action-preview"]')?.textContent ?? "";
      expect(text).toContain("line one");
      expect(text).toContain("First 2 of 10 lines");
    });
    expect(getCommandProgramReceipt).toHaveBeenCalledWith("sess-1", "prog-1", {
      limit: 6,
      cursor: undefined,
      activity_id: "act-1",
    });
  });

  it("caches settled receipt output by program revision and renders fresh bytes on a later revision or unversioned remount", async () => {
    const receiptPage = (revision: number, text: string) => ({
      program: { id: "prog-cache", state: "completed", activity_revision: revision },
      executions: [
        {
          execution_id: `exec-${revision}`,
          state: "completed",
          status_code: 0,
          outputs: [
            { stream: "stdout", ref: `ref-${revision}`, size_bytes: text.length, complete: true, redacted: false, preview: text, preview_truncated: false, line_count: 1 },
          ],
        },
      ],
    });
    const getCommandProgramReceipt = vi.fn()
      .mockResolvedValueOnce(receiptPage(1, "output-v1\n"))
      .mockResolvedValueOnce(receiptPage(2, "output-v2\n"))
      .mockResolvedValueOnce(receiptPage(3, "unversioned-1\n"))
      .mockResolvedValueOnce(receiptPage(4, "unversioned-2\n"));
    const client = stubClient({ getCommandProgramReceipt });
    const settledAction: CardAction = {
      ...descriptor,
      status: "done",
      preview: { kind: "output", receipts: [{ program_id: "prog-cache", activity_id: "act-1" }] },
    };
    const partAtRev = (rev: number): ToolPartView => ({
      ...part(),
      commandProgram: { id: "prog-cache", state: "completed", activity_revision: rev } as NonNullable<ToolPartView["commandProgram"]>,
    });

    const first = render(() => <ActionCard part={partAtRev(1)} action={settledAction} sessionId="sess-1" client={client} />);
    open(first.container);
    await waitFor(() => expect(first.container.querySelector('[data-testid="action-preview"]')?.textContent).toContain("output-v1"));
    expect(getCommandProgramReceipt).toHaveBeenCalledTimes(1);
    first.unmount();

    // Remounting at the same settled revision hits the cache.
    const sameRev = render(() => <ActionCard part={partAtRev(1)} action={settledAction} sessionId="sess-1" client={client} />);
    open(sameRev.container);
    await waitFor(() => expect(sameRev.container.querySelector('[data-testid="action-preview"]')?.textContent).toContain("output-v1"));
    expect(getCommandProgramReceipt).toHaveBeenCalledTimes(1);
    sameRev.unmount();

    // Remounting at a later revision bypasses the older entry and renders fresh bytes.
    const nextRev = render(() => <ActionCard part={partAtRev(2)} action={settledAction} sessionId="sess-1" client={client} />);
    open(nextRev.container);
    await waitFor(() => expect(nextRev.container.querySelector('[data-testid="action-preview"]')?.textContent).toContain("output-v2"));
    expect(getCommandProgramReceipt).toHaveBeenCalledTimes(2);
    nextRev.unmount();

    // Without an authoritative revision token, remounting always fetches fresh output.
    const unversioned1 = render(() => <ActionCard part={part()} action={settledAction} sessionId="sess-1" client={client} />);
    open(unversioned1.container);
    await waitFor(() => expect(unversioned1.container.querySelector('[data-testid="action-preview"]')?.textContent).toContain("unversioned-1"));
    expect(getCommandProgramReceipt).toHaveBeenCalledTimes(3);
    unversioned1.unmount();

    const unversioned2 = render(() => <ActionCard part={part()} action={settledAction} sessionId="sess-1" client={client} />);
    open(unversioned2.container);
    await waitFor(() => expect(unversioned2.container.querySelector('[data-testid="action-preview"]')?.textContent).toContain("unversioned-2"));
    expect(getCommandProgramReceipt).toHaveBeenCalledTimes(4);
    unversioned2.unmount();
  });

  it("indexes and searches folded tool part members", async () => {
    const folded: ToolPartView = {
      ...part(),
      toolCallId: "lead-call",
      output: "alpha",
      foldMembers: [
        { ...part(), id: "row-2", toolCallId: "member-call", output: "found needle here" },
      ],
    };
    expect(toolPartFindCorpus(folded)).toContain("found needle here");
    const { matches, incomplete } = await searchToolPart(folded, "sess-1", "needle", false, new AbortController().signal);
    expect(incomplete).toBe(false);
    expect(matches).toEqual([
      { from: 6, to: 12, field: "tool_output", toolCallId: "member-call" },
    ]);
  });

  it("renders every retired tool a stored transcript may name", () => {
    const retired = retiredToolNames();
    expect(retired.length).toBeGreaterThan(0);
    for (const tool of retired) {
      const p = { ...part(), tool, output: JSON.stringify({ status: "completed" }) };
      const { container, unmount } = render(() => (
        <ActionCard part={p} action={pendingAction(p)} />
      ));
      expect(container.querySelector('[data-testid="action-card"]'), tool).not.toBeNull();
      unmount();
    }
  });
});
