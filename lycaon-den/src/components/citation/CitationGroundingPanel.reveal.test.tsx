import { readFileSync } from "node:fs";
import { join } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@solidjs/testing-library";
import type { Message, WorkerTask } from "../../api/types.ts";
import { buildCitationGroundingView } from "../../chat/grounding/citation-grounding-model.ts";
import {
  createTranscriptViewportController,
  registerTranscriptViewport,
} from "../../chat/stream/transcript-viewport.tsx";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import { SessionTranscript } from "../transcript/transcript-viewport-test-harness.tsx";
import { resetSessionTranscriptChatTest } from "../transcript/session-transcript-chat-test-harness.ts";
import { WorkerEvidenceSection } from "../worker/WorkerEvidenceSection.tsx";
import { CitationGroundingPanel } from "./CitationGroundingPanel.tsx";

const REPO_ROOT = join(import.meta.dirname, "../../../..");
const EVIDENCE_KINDS_PATH = join(
  REPO_ROOT,
  "lycaon/config/packs/painted-wolf/platform/guidance/evidence-kinds.yaml",
);

type EvidenceKindSpec = {
  kind: string;
  shape: string;
};

function loadEvidenceKinds(): EvidenceKindSpec[] {
  const text = readFileSync(EVIDENCE_KINDS_PATH, "utf8");
  const start = text.indexOf("evidence_kinds:");
  const end = text.indexOf("\ntools:");
  const slice = text.slice(start >= 0 ? start : 0, end >= 0 ? end : undefined);
  return [...slice.matchAll(/^  ([a-z_]+):\s+\{\s*shape:\s*([a-z_]+)/gm)].map((m) => ({
    kind: m[1]!,
    shape: m[2]!,
  }));
}

function mountRevealViewport(sessionId: string, toolCallId: string) {
  const stream = document.createElement("div");
  stream.className = "den-chat-stream";
  stream.dataset.sessionId = sessionId;
  const disclosureKey = transcriptDisclosureKey.activitySpan("span-1");
  const shell = document.createElement("div");
  shell.dataset.disclosureKey = disclosureKey;
  const target = document.createElement("div");
  target.dataset.toolCallId = toolCallId;
  shell.append(target);
  stream.append(shell);
  document.body.append(stream);

  const controller = createTranscriptViewportController({ sessionId: () => sessionId });
  controller.attachStream(stream);
  const releaseController = registerTranscriptViewport(controller);
  const revealAnchor = vi.spyOn(controller, "revealAnchor").mockResolvedValue(true);
  vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});

  return {
    stream,
    controller,
    disclosureKey,
    revealAnchor,
    cleanup: () => {
      releaseController();
      stream.remove();
    },
  };
}

afterEach(() => {
  cleanup();
  document.body.replaceChildren();
  vi.restoreAllMocks();
  return resetSessionTranscriptChatTest();
});

describe("CitationGroundingPanel show-in-chat reveal (HP03)", () => {
  it("opens the cited tool card disclosure in a mounted transcript when clicked", async () => {
    const messages: Message[] = [
      {
        id: "a-cmd",
        ord: 1,
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "",
        tool_calls: [{ id: "call-cmd-1", name: "command", args: { command: "go test ./..." } }],
        created_at: "2026-12-06T00:00:00Z",
      },
      {
        id: "r-cmd",
        ord: 2,
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: "PASS",
        tool_result: {
          assistant_message_id: "a-cmd",
          tool_call_id: "call-cmd-1",
          tool: "command",
          content: "PASS",
          outcome: "completed",
        },
        created_at: "2026-12-06T00:00:01Z",
      },
      {
        id: "a-note",
        ord: 3,
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "The test suite passed.",
        grounding: {
          traced: true,
          cited_evidence: [
            { handle: "command#1", tool_call_id: "call-cmd-1", verdict: "traced" },
          ],
        },
        created_at: "2026-12-06T00:00:02Z",
      },
    ];

    const { container } = render(() => (
      <SessionTranscript
        layout="chat"
        sessionId="sess-mounted-reveal"
        projectId="proj-1"
        messages={messages}
      />
    ));
    await Promise.resolve();

    const activitiesShell = container.querySelector<HTMLElement>('[data-testid="activity-span-card"]')!;
    expect(activitiesShell.getAttribute("data-expanded")).toBe("false");

    const chicklet = container.querySelector<HTMLElement>('[data-testid="citation-evidence-chicklet"]')!;
    const chickletToggle = within(chicklet).getByRole("button");
    chickletToggle.click();

    const revealBtn = await waitFor(() =>
      within(chicklet).getByRole("button", { name: "Show in chat command#1" }),
    );
    expect(revealBtn.textContent).toBe("Show in chat");
    expect(revealBtn.hasAttribute("title")).toBe(false);
    expect(revealBtn.hasAttribute("data-tip")).toBe(false);

    revealBtn.click();

    await waitFor(() => {
      expect(activitiesShell.getAttribute("data-expanded")).toBe("true");
      expect(container.querySelector('[data-tool-call-id="call-cmd-1"]')).toBeTruthy();
    });
  });

  it("omits the control for cited rows without tool_call_id", () => {
    const view = buildCitationGroundingView({
      traced: true,
      cited_evidence: [
        { handle: "command#1", verdict: "traced" },
        { handle: "read#2", path: "src/app.ts", line: 12, verdict: "matched" },
      ],
    });
    render(() => (
      <CitationGroundingPanel
        view={view}
        exploreContext={{ sessionId: "sess-no-call-id" }}
      />
    ));
    expect(screen.queryByTestId("citation-grounding-row-reveal")).toBeNull();
    expect(screen.queryByRole("button", { name: /^Show in chat/ })).toBeNull();
  });

  it("does not show the control in the worker panel even when tool_call_id is present", () => {
    const worker: WorkerTask = {
      id: "w-1",
      parent_session_id: "sess-parent",
      child_session_id: "sess-child",
      project_id: "proj-1",
      leg_id: "leg-a",
      agent_type: "implementer",
      worker_name: "implementer",
      status: "complete",
      created_at: "2026-12-06T00:00:00Z",
      result: {
        grounding: {
          traced: true,
          cited_evidence: [
            { handle: "command#1", tool_call_id: "call-worker-1", verdict: "traced" },
          ],
        },
      },
    };
    render(() => (
      <WorkerEvidenceSection worker={worker} onSelect={() => {}} />
    ));
    expect(screen.getByTestId("citation-grounding-panel")).toBeTruthy();
    expect(screen.queryByTestId("citation-grounding-row-reveal")).toBeNull();
    expect(screen.queryByRole("button", { name: /^Show in chat/ })).toBeNull();
  });

  it("does not show the control in worker transcript layout", () => {
    const messages: Message[] = [
      {
        id: "w-msg-1",
        ord: 1,
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "Worker finished.",
        grounding: {
          traced: true,
          cited_evidence: [
            { handle: "command#1", tool_call_id: "call-worker-2", verdict: "traced" },
          ],
        },
        created_at: "2026-12-06T00:00:00Z",
      },
    ];
    render(() => (
      <SessionTranscript
        layout="worker"
        sessionId="sess-worker-layout"
        projectId="proj-1"
        messages={messages}
      />
    ));
    expect(screen.queryByTestId("citation-grounding-row-reveal")).toBeNull();
  });

  it("I4: for every evidence kind, offers reveal iff tool_call_id is present and requests reveal in that session", async () => {
    const kinds = loadEvidenceKinds();
    expect(kinds.length).toBeGreaterThan(20);

    for (const { kind, shape } of kinds) {
      const sessionId = `sess-i4-${kind}`;
      const callId = `call-${kind}-1`;
      const hasPath = shape === "file_region" || shape === "artifact";
      const path = hasPath ? `src/${kind}.ts` : undefined;
      const expectedLabel = path ? `${path}:7` : `${kind}#1`;

      const viewport = mountRevealViewport(sessionId, callId);
      try {
        const view = buildCitationGroundingView({
          traced: true,
          cited_evidence: [
            {
              handle: `${kind}#1`,
              ...(path ? { path, line: 7 } : {}),
              tool_call_id: callId,
              verdict: "traced",
            },
            {
              handle: `${kind}#2`,
              ...(path ? { path, line: 9 } : {}),
              verdict: "traced",
            },
          ],
        });

        render(() => (
          <CitationGroundingPanel
            view={view}
            projectId="proj-i4"
            exploreContext={{ sessionId }}
          />
        ));

        const rows = screen.getAllByTestId("citation-grounding-citation");
        expect(rows).toHaveLength(2);

        const withIdBtn = within(rows[0]!).getByRole("button", {
          name: `Show in chat ${expectedLabel}`,
        });
        expect(withIdBtn.textContent).toBe("Show in chat");
        expect(within(rows[1]!).queryByTestId("citation-grounding-row-reveal")).toBeNull();

        withIdBtn.click();

        await waitFor(() => {
          expect(viewport.revealAnchor).toHaveBeenCalledWith(
            {
              chicklet: "tool",
              anchorId: callId,
              ...(path ? { path } : {}),
              persistExpansion: true,
            },
            { align: "start" },
          );
          expect(viewport.controller.disclosures.isOpen(viewport.disclosureKey)).toBe(true);
        });

        cleanup();

        render(() => (
          <CitationGroundingPanel
            view={view}
            projectId="proj-i4"
            exploreContext={{ sessionId, allowChatReveal: false }}
          />
        ));
        expect(screen.queryByTestId("citation-grounding-row-reveal")).toBeNull();
      } finally {
        cleanup();
        viewport.cleanup();
      }
    }
  });
});
