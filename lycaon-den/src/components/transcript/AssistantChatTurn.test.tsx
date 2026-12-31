import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { Message, WorkflowRun, WorkflowSummary } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { AssistantChatTurn } from "./AssistantChatTurn.tsx";
import {
  createTranscriptViewportController,
  registerTranscriptViewport,
} from "../../chat/stream/transcript-viewport.tsx";
import { pinnedRevealTool } from "../../chat/transcript/presentation/transcript-reveal.ts";

vi.mock("../../platform/files/save-file.ts", () => ({
  downloadExport: vi.fn(),
}));

import { downloadExport } from "../../platform/files/save-file.ts";

const catalog: WorkflowSummary[] = [
  {
    id: "security-survey",
    version: "1.0.0",
    name: "Security",
    report_enabled: true,
  },
];

const completeRun: WorkflowRun = {
  id: "run-survey",
  session_id: "s1",
  workflow_id: "security-survey",
  workflow_version: "1.0.0",
	revision: 1,
  status: "complete",
  ui: { current_phase_label: "Done", report_available: true },
  current_phase: "done",
  created_at: "t",
  updated_at: "t",
};

function groundedMessage(overrides: Partial<Message> = {}): Message {
  return {
    id: "msg-1",
    role: "assistant",
    content: "Survey complete.",
    created_at: "t",
    kind: "completion_report",
    workflow_run_id: "run-survey",
    completion_report: { scope: "run", surface_id: "implement_synthesis", phase: "report" },
    grounding: {
      traced: true,
    },
    ...overrides,
  } as Message;
}

function seedStore(runs: WorkflowRun[]) {
  const store = createAppStore();
  const sessionId = runs[0]?.session_id ?? "session-1";
  store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: sessionId, id: sessionId, owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "project-1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
  store.actions.setWorkflowState(sessionId, store.state.sessionViewEpoch, {
    workflowRuns: runs,
    workflowCatalog: catalog,
    blueprints: [],
  });
  return store;
}

describe("AssistantChatTurn report download", () => {
  it("shows Download report on a grounded closeout of a report-enabled terminal run", async () => {
    const unrelatedRun: WorkflowRun = {
      ...completeRun,
      id: "run-unrelated",
      ui: { current_phase_label: "Other", report_available: false },
    };
    const store = seedStore([unrelatedRun, completeRun]);
    const blob = new Blob(["%PDF"], { type: "application/pdf" });
    const getWorkflowRunReport = vi
      .fn()
      .mockResolvedValue({ blob, filename: "report.pdf" });
    const client = { getWorkflowRunReport } as never;
    const messages = [groundedMessage()];
    vi.mocked(downloadExport).mockClear();

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Survey complete." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        client={client}
        appStore={store}
      />
    ));

    expect(screen.getByTestId("workflow-download-report")).toBeTruthy();
    fireEvent.click(screen.getByTestId("workflow-download-report"));
    await waitFor(() => {
      expect(getWorkflowRunReport).toHaveBeenCalledWith("run-survey");
      expect(downloadExport).toHaveBeenCalledWith(blob, "report.pdf");
    });
  });

  it("hides Download report when the run is still running", () => {
    const store = seedStore([{ ...completeRun, status: "running", ui: { current_phase_label: "Done", report_available: false } }]);
    const messages = [groundedMessage()];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Working…" }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        client={{ getWorkflowRunReport: vi.fn() } as never}
        appStore={store}
      />
    ));
    expect(screen.queryByTestId("workflow-download-report")).toBeNull();
  });

  it("hides Download report without grounding", () => {
    const store = seedStore([completeRun]);
    const messages = [groundedMessage({ grounding: undefined })];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Draft" }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        client={{ getWorkflowRunReport: vi.fn() } as never}
        appStore={store}
      />
    ));
    expect(screen.queryByTestId("workflow-download-report")).toBeNull();
  });

  // A phase report is a phase's deliverable, not the run's. The run's own PDF
  // is addressed from the report the declared report phase produced.
  it("hides Download report on a phase-scoped report", () => {
    const store = seedStore([completeRun]);
    const messages = [
      groundedMessage({
        completion_report: { scope: "phase", phase: "execute" },
      } as Partial<Message>),
    ];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Phase done." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        client={{ getWorkflowRunReport: vi.fn() } as never}
        appStore={store}
      />
    ));
    expect(screen.queryByTestId("workflow-download-report")).toBeNull();
  });

  // A report that states no scope belongs to no scope, so neither route claims
  // it — the record, not the reader, decides what it is.
  it("hides Download report when the record states no scope", () => {
    const store = seedStore([completeRun]);
    const messages = [groundedMessage({ completion_report: undefined } as Partial<Message>)];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Survey complete." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        client={{ getWorkflowRunReport: vi.fn() } as never}
        appStore={store}
      />
    ));
    expect(screen.queryByTestId("workflow-download-report")).toBeNull();
  });
});

describe("AssistantChatTurn ordinary completion", () => {
  it.each(["session", "phase"] as const)("never exposes a document for %s scope", (scope) => {
    const messages = [groundedMessage({ completion_report: { scope } })];
    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Done." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        sessionId="s1"
        appStore={seedStore([completeRun])}
        client={{ getWorkflowRunReport: vi.fn() } as never}
      />
    ));
    expect(screen.queryByTestId("workflow-download-report")).toBeNull();
  });
});

describe("AssistantChatTurn agent note", () => {
  it("renders the bound command handle inline in a reopened progress note", () => {
    const messages = [
      groundedMessage({
        kind: "agent_note",
        completion_report: undefined,
        content: "As reported by command#23.",
        grounding: {
          traced: true,
          cited_evidence: [{ handle: "command#23", verdict: "traced" as const }],
          checks: [
            {
              id: "path_citations",
              label: "Path citations",
              status: "passed" as const,
              kind: "citation" as const,
              summary: "1 citation(s) matched",
            },
          ],
        },
        workflow_run_id: undefined,
      }),
    ];

    render(() => (
      <AssistantChatTurn
        item={{
          kind: "assistant",
          key: "msg-1",
          text: "As reported by command#23.",
        }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        projectId="p1"
      />
    ));

    const article = screen.getByTestId("transcript-article-assistant");
    expect(article.textContent).toContain("As reported by command#23.");
    expect(article.getAttribute("data-kind")).toBe("agent_note");
    expect(screen.getByTestId("citation-evidence-chicklet")).toBeTruthy();
    expect(screen.queryByTestId("workflow-download-report")).toBeNull();
  });

  it("shows an exempt note as a note with no evidence state", () => {
    const messages = [
      groundedMessage({
        kind: "agent_note",
        grounding: { traced: true, evidence_optional: true },
      }),
    ];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "I'll inspect the auth paths." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
      />
    ));

    expect(
      screen.getByTestId("transcript-article-assistant").getAttribute("data-kind"),
    ).toBe("agent_note");
    expect(screen.queryByTestId("citation-evidence-chicklet")).toBeNull();
    expect(screen.getByTestId("transcript-article-assistant").textContent).not.toMatch(/grounded/i);
  });

  it("leaves a normal assistant row unmarked as a note", () => {
    const messages = [groundedMessage()];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Survey complete." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
      />
    ));

    expect(
      screen.getByTestId("transcript-article-assistant").hasAttribute("data-kind"),
    ).toBe(false);
  });
});

describe("AssistantChatTurn message actions", () => {
  it("renders the assistant action toolbar after grounding chrome", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(Date.parse("2026-09-12T18:00:00Z"));
    try {
      const onCopy = vi.fn();
      const messages = [
        groundedMessage({
          created_at: "2026-09-12T17:55:00Z",
          grounding: {
            traced: true,
            cited_evidence: [{ path: "src/foo.ts", line: 12 }],
          },
        }),
      ];

      const { container } = render(() => (
        <AssistantChatTurn
          item={{ kind: "assistant", key: "msg-1", text: "Survey complete." }}
          wireRow={() => messages.find((row) => row.id === "msg-1")}
          projectId="p1"
          onCopy={onCopy}
        />
      ));

      const bubble = container.querySelector(".bubble--assistant")!;
      const chicklet = screen.getByTestId("citation-evidence-chicklet");
      const toolbar = screen.getByTestId("message-actions");
      expect(bubble.contains(toolbar)).toBe(false);
      expect(
        Boolean(chicklet.compareDocumentPosition(toolbar) & Node.DOCUMENT_POSITION_FOLLOWING),
      ).toBe(true);
      expect(toolbar.getAttribute("data-align")).toBe("start");
      expect(screen.getByTestId("message-time").textContent).toBe("5m ago");
      fireEvent.click(screen.getByTestId("bubble-copy"));
      expect(onCopy).toHaveBeenCalledWith("Survey complete.");
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("AssistantChatTurn prose citation links", () => {
  it("linkifies a cited path mentioned in the answer prose", () => {
    const messages = [
      groundedMessage({
        content: "The guard lives in `src/foo.ts` now.",
        grounding: {
          traced: true,
          cited_evidence: [{ path: "src/foo.ts", line: 42 }],
        },
      }),
    ];

    const { container } = render(() => (
      <AssistantChatTurn
        item={{
          kind: "assistant",
          key: "msg-1",
          text: "The guard lives in `src/foo.ts` now.",
        }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        projectId="p1"
      />
    ));

    const button = container.querySelector(
      ".assistant-prose .den-source-path-link",
    );
    expect(button).toBeTruthy();
    expect(button?.getAttribute("data-den-source-path")).toBe("src/foo.ts");
    expect(button?.getAttribute("data-den-source-line")).toBe("42");
  });

  it("keeps prose mentions plain when the cited path is not openable", () => {
    const messages = [
      groundedMessage({
        content: "See `src/dir` for the layout.",
        grounding: {
          traced: true,
          cited_evidence: [{ path: "src/dir", openable: false }],
        },
      }),
    ];

    const { container } = render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "See `src/dir` for the layout." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        projectId="p1"
      />
    ));

    expect(
      container.querySelector(".assistant-prose .den-source-path-link"),
    ).toBeNull();
  });

  it("keeps uncited paths plain without a durable navigation ref", () => {
    const messages = [
      groundedMessage({
        content: "Never hand-edit `docs/openapi.yaml`.",
        grounding: { traced: false, host_assembled: true },
      }),
    ];

    const { container } = render(() => (
      <AssistantChatTurn
        item={{
          kind: "assistant",
          key: "msg-1",
          text: "Never hand-edit `docs/openapi.yaml`.",
        }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        projectId="p1"
      />
    ));

    expect(
      container.querySelector(".assistant-prose .den-source-path-link"),
    ).toBeNull();
  });

  it("opens a standalone path fence from durable host navigation metadata", () => {
    const path = "lycaon/config/packs/painted-wolf/security/host/detection-packs";
    const content = `Where the rules live\n\n\`\`\`\n${path}/\n\`\`\``;
    const messages = [
      groundedMessage({
        content,
        grounding: { traced: false, host_assembled: true },
        navigation_refs: [
          {
            id: "ref-1", syntax: "fence", status: "resolved", explicit: true, mention: `${path}/`,
            project_id: "p1",
            root_id: "root-1",
            path,
            entry_kind: "folder",
          },
        ],
      }),
    ];

    const { container } = render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: content }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
        projectId="p1"
      />
    ));

    const button = container.querySelector(
      ".assistant-prose .den-source-path-block .den-source-path-link",
    );
    expect(button?.getAttribute("data-den-source-path")).toBe(path);
    expect(button?.getAttribute("data-den-project-root-id")).toBe("root-1");
    expect(button?.getAttribute("data-den-project-path-kind")).toBe("folder");
  });
});

describe("AssistantChatTurn verification summary", () => {
  const failedSummary = {
    requested_check: {
      objective_id: "obj-gate",
      subject: "Full verification gate",
      decision: "failed" as const,
      reason: "Exit 255",
    },
    attempts: [
      {
        check_ref: "call-gate-1",
        tool_call_id: "call-gate-1",
        display_name: "./task check",
        objective_id: "obj-gate",
        run_disposition: "exact" as const,
        execution_state: "executed" as const,
        observed_verdict: "failed" as const,
        exit_code: 255,
        assertion_satisfied: false,
        source_match: "current" as const,
        coverage: "declared_objective" as const,
        detail_ref: "output:program:gate-1",
      },
    ],
    omitted_count: 0,
  };

  it("renders host verification summary immediately above assistant prose even when model prose is overconfident", async () => {
    const messages = [
      groundedMessage({
        content: "All checks passed and the change is ready to ship.",
        completion_report: {
          scope: "session",
          verification_summary: failedSummary,
        },
      }),
    ];

    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const release = registerTranscriptViewport(controller);
    const revealAnchor = vi.spyOn(controller, "revealAnchor").mockResolvedValue("revealed");
    vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});
    try {
      const { container } = render(() => (
        <div class="den-chat-stream" data-session-id="s1">
          <div data-tool-call-id="call-gate-1">{"log line\n".repeat(600)}</div>
          <AssistantChatTurn
            item={{
              kind: "assistant",
              key: "msg-1",
              text: "All checks passed and the change is ready to ship.",
            }}
            wireRow={() => messages.find((row) => row.id === "msg-1")}
            sessionId="s1"
            revealSessionId="s1"
          />
        </div>
      ));
      controller.attachStream(container.querySelector<HTMLElement>(".den-chat-stream")!);

      const summary = screen.getByTestId("verification-summary");
      const prose = container.querySelector(".assistant-prose")!;
      expect(summary).toBeTruthy();
      expect(prose).toBeTruthy();
      expect(
        Boolean(summary.compareDocumentPosition(prose) & Node.DOCUMENT_POSITION_FOLLOWING),
      ).toBe(true);
      expect(screen.getByTestId("verification-summary-decision").textContent).toBe("Failed");

      fireEvent.click(screen.getByTestId("verification-attempt-reveal"));
      await waitFor(() => {
        expect(pinnedRevealTool()).toEqual({
          sessionId: "s1",
          toolCallId: "call-gate-1",
        });
        expect(revealAnchor).toHaveBeenCalledWith(
          { chicklet: "tool", anchorId: "call-gate-1", persistExpansion: true },
          { align: "start" },
        );
      });
    } finally {
      release();
    }
  });

  it("omits verification summary for historical reports without verification_summary", () => {
    const messages = [
      groundedMessage({
        completion_report: { scope: "session" },
      }),
    ];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Historical reply." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
      />
    ));

    expect(screen.queryByTestId("verification-summary")).toBeNull();
  });

  it("omits verification summary for agent_note rows", () => {
    const messages = [
      groundedMessage({
        kind: "agent_note",
        completion_report: {
          scope: "session",
          verification_summary: failedSummary,
        },
      }),
    ];

    render(() => (
      <AssistantChatTurn
        item={{ kind: "assistant", key: "msg-1", text: "Mid-turn note." }}
        wireRow={() => messages.find((row) => row.id === "msg-1")}
      />
    ));

    expect(screen.queryByTestId("verification-summary")).toBeNull();
  });

  it("uses the same presentation for streaming settlement and transcript reload and reveals long tool output after reload", async () => {
    const msg = groundedMessage({
      content: "Done.",
      completion_report: {
        scope: "session",
        verification_summary: failedSummary,
      },
    });

    const streamingView = render(() => (
      <div class="den-chat-stream" data-session-id="s1">
        <AssistantChatTurn
          item={{ kind: "assistant", key: "msg-stream", text: "Done." }}
          wireRow={() => ({ ...msg, status: "streaming" })}
          sessionId="s1"
          revealSessionId="s1"
          streaming
        />
      </div>
    ));
    const streamingText = streamingView.getByTestId("verification-summary").textContent;
    streamingView.unmount();

    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const release = registerTranscriptViewport(controller);
    const revealAnchor = vi.spyOn(controller, "revealAnchor").mockResolvedValue("revealed");
    const ensureVisible = vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});
    try {
      const reloadView = render(() => (
        <div class="den-chat-stream" data-session-id="s1">
          <div data-tool-call-id="call-gate-1">{"long output\n".repeat(500)}</div>
          <AssistantChatTurn
            item={{ kind: "assistant", key: "msg-reload", text: "Done." }}
            wireRow={() => ({ ...msg, status: "complete" })}
            sessionId="s1"
            revealSessionId="s1"
          />
        </div>
      ));
      controller.attachStream(reloadView.container.querySelector<HTMLElement>(".den-chat-stream")!);
      const reloadText = reloadView.getByTestId("verification-summary").textContent;

      expect(streamingText).toBe(reloadText);
      fireEvent.click(reloadView.getByTestId("verification-attempt-reveal"));
      await waitFor(() => {
        expect(pinnedRevealTool()).toEqual({
          sessionId: "s1",
          toolCallId: "call-gate-1",
        });
        expect(revealAnchor).toHaveBeenCalledWith(
          { chicklet: "tool", anchorId: "call-gate-1", persistExpansion: true },
          { align: "start" },
        );
        expect(ensureVisible).toHaveBeenCalled();
      });
    } finally {
      release();
    }
  });
});
