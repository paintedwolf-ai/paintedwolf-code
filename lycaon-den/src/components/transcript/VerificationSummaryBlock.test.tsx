import { describe, expect, it, vi } from "vitest";
import { createSignal } from "solid-js";
import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import type {
  CompletionReportVerificationSummary,
  SearchHit,
} from "../../api/types.ts";
import {
  lintSearchQuery,
  queryFilterOccurrences,
} from "../../search/search-query-model.ts";
import { openSearchHit } from "../../search/search-hit-open.ts";
import {
  createTranscriptViewportController,
  registerTranscriptViewport,
} from "../../chat/stream/transcript-viewport.tsx";
import { pinnedRevealTool } from "../../chat/transcript/presentation/transcript-reveal.ts";
import type { TranscriptRevealResult } from "../../chat/transcript/presentation/transcript-reveal-target.ts";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import { VerificationSummaryBlock } from "./VerificationSummaryBlock.tsx";

function registerTestViewport(sessionId: string) {
  const controller = createTranscriptViewportController({ sessionId: () => sessionId });
  const release = registerTranscriptViewport(controller);
  const revealAnchor = vi.spyOn(controller, "revealAnchor").mockResolvedValue("revealed");
  const ensureVisible = vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});
  return { controller, revealAnchor, ensureVisible, release };
}

describe("VerificationSummaryBlock", () => {
  it("renders mixed outcomes: failed requested check first, blocked rerun separately without verdict, then scoped pass", async () => {
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-ci",
        subject: "Full CI gate",
        version: "abc1234",
        decision: "failed",
        reason: "Exit 255 on integration lane",
      },
      attempts: [
        {
          check_ref: "call-full-1",
          tool_call_id: "call-full-1",
          display_name: "./task check",
          objective_id: "obj-ci",
          observed_version: "abc1234",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "failed",
          exit_code: 255,
          assertion_satisfied: false,
          source_match: "current",
          coverage: "declared_objective",
          detail_ref: "output:program:full-1",
        },
        {
          check_ref: "prog-rerun-2",
          display_name: "docker unit rerun",
          objective_id: "obj-ci",
          run_disposition: "exact",
          execution_state: "unstarted",
          source_match: "current",
          coverage: "declared_objective",
          refusal_code: "SANDBOX_DENIED",
          detail_ref: "receipt:refused-2",
        },
        {
          check_ref: "call-scoped-3",
          tool_call_id: "call-scoped-3",
          display_name: "two-file unit rerun",
          objective_id: "obj-ci",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "current",
          coverage: "related_attempt",
          detail_ref: "tool-output/scoped-3.log",
        },
      ],
      omitted_count: 0,
    };

    const vp = registerTestViewport("sess-a1");
    try {
      const { container } = render(() => (
        <div class="den-chat-stream" data-session-id="sess-a1">
          <div data-tool-call-id="call-full-1">{"x".repeat(4500)}</div>
          <div data-tool-call-id="call-scoped-3">scoped output</div>
          <VerificationSummaryBlock
            summary={summary}
            sessionId="sess-a1"
            revealSessionId="sess-a1"
          />
        </div>
      ));
      vp.controller.attachStream(container.querySelector<HTMLElement>(".den-chat-stream")!);

      expect(screen.getByTestId("verification-summary-heading").textContent).toBe("Verification");
      expect(screen.getByTestId("verification-summary-decision").textContent).toBe("Failed");

      const requested = screen.getByTestId("verification-requested-check");
      const blockedGroup = screen.getByTestId("verification-blocked-or-running");
      const relatedGroup = screen.getByTestId("verification-related-checks");

      // Ordering: requested + primary executed -> blocked/running -> related
      expect(
        Boolean(requested.compareDocumentPosition(blockedGroup) & Node.DOCUMENT_POSITION_FOLLOWING),
      ).toBe(true);
      expect(
        Boolean(blockedGroup.compareDocumentPosition(relatedGroup) & Node.DOCUMENT_POSITION_FOLLOWING),
      ).toBe(true);
      expect(blockedGroup.textContent).toContain("Blocked or running");
      expect(blockedGroup.textContent).not.toContain("Later attempts");

      // Primary executed attempt with tool_call_id reveals the real tool card (even with >4000-char output)
      const primary = within(requested).getByTestId("verification-primary-attempt");
      expect(within(primary).getByTestId("verification-attempt-status").textContent).toBe("Failed");
      expect(primary.textContent).toContain("Exit 255");
      expect(primary.textContent).toContain("Assertion not satisfied");

      fireEvent.click(within(primary).getByTestId("verification-attempt-reveal"));
      await waitFor(() => {
        expect(pinnedRevealTool()).toEqual({
          sessionId: "sess-a1",
          toolCallId: "call-full-1",
        });
        expect(vp.revealAnchor).toHaveBeenCalledWith(
          { chicklet: "tool", anchorId: "call-full-1", persistExpansion: true },
          { align: "start" },
        );
      });

      // Blocked pre-spawn rerun with no tool_call_id has no verdict and no broken reveal/detail link
      const blockedRow = within(blockedGroup).getByTestId("verification-attempt");
      expect(blockedRow.getAttribute("data-execution-state")).toBe("unstarted");
      expect(blockedRow.hasAttribute("data-verdict")).toBe(false);
      expect(within(blockedRow).getByTestId("verification-attempt-status").textContent).toBe("Blocked");
      expect(blockedRow.textContent).toContain("Refusal: SANDBOX_DENIED");
      expect(blockedRow.textContent).not.toContain("Passed");
      expect(blockedRow.textContent).not.toContain("Failed");
      expect(within(blockedRow).queryByTestId("verification-attempt-reveal")).toBeNull();
      expect(within(blockedRow).queryByTestId("verification-attempt-detail")).toBeNull();

      // Scoped pass stays in related checks and reveals its tool card
      const relatedRow = within(relatedGroup).getByTestId("verification-attempt");
      expect(within(relatedRow).getByTestId("verification-attempt-status").textContent).toBe("Passed");
      expect(relatedRow.textContent).toContain("Scoped");
      fireEvent.click(within(relatedRow).getByTestId("verification-attempt-reveal"));
      await waitFor(() => {
        expect(pinnedRevealTool()).toEqual({
          sessionId: "sess-a1",
          toolCallId: "call-scoped-3",
        });
      });
    } finally {
      vp.release();
    }
  });

  it("keeps primary empty for subset-only passes (no exact run) and preserves Scoped disposition", () => {
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-ci",
        subject: "Full CI gate",
        decision: "unverified",
        reason: "Only a subset ran",
      },
      attempts: [
        {
          check_ref: "call-subset-1",
          display_name: "go test ./internal/foo",
          objective_id: "obj-ci",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "current",
          coverage: "related_attempt",
        },
      ],
      omitted_count: 0,
    };

    render(() => <VerificationSummaryBlock summary={summary} />);

    expect(screen.queryByTestId("verification-primary-attempt")).toBeNull();
    const related = screen.getByTestId("verification-related-checks");
    const row = within(related).getByTestId("verification-attempt");
    expect(row.textContent).toContain("Scoped");
    expect(row.textContent).toContain("go test ./internal/foo");
  });

  it("keeps primary empty for stale or prior-intent exact results", () => {
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-oauth",
        subject: "OAuth callback journey",
        decision: "unverified",
      },
      attempts: [
        {
          check_ref: "call-stale",
          display_name: "stale exact check",
          objective_id: "obj-oauth",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "different_source",
          stale_reason: "observed_file_change",
          coverage: "declared_objective",
        },
        {
          check_ref: "call-prior",
          display_name: "prior-intent exact check",
          objective_id: "obj-oauth",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "current",
          prior_user_intent: true,
          coverage: "declared_objective",
        },
        {
          check_ref: "call-unknown-src",
          display_name: "unknown-source exact check",
          objective_id: "obj-oauth",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "unknown",
          coverage: "declared_objective",
        },
      ],
      omitted_count: 0,
    };

    render(() => <VerificationSummaryBlock summary={summary} />);

    expect(screen.queryByTestId("verification-primary-attempt")).toBeNull();
    const related = screen.getByTestId("verification-related-checks");
    expect(within(related).getAllByTestId("verification-attempt")).toHaveLength(3);
    expect(related.textContent).toContain("Different source (observed file change)");
    expect(related.textContent).toContain("Prior request");
    expect(related.textContent).toContain("Source unknown");
  });

  it("handles a blocked attempt preceding an exact success without claiming chronology", () => {
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-gate",
        subject: "Full verification gate",
        decision: "verified",
      },
      attempts: [
        {
          check_ref: "call-blocked-first",
          display_name: "initial blocked attempt",
          objective_id: "obj-gate",
          run_disposition: "exact",
          execution_state: "unstarted",
          source_match: "current",
          coverage: "declared_objective",
          refusal_code: "APPROVAL_REQUIRED",
        },
        {
          check_ref: "call-pass-second",
          display_name: "approved full gate",
          objective_id: "obj-gate",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "current",
          coverage: "declared_objective",
          detail_ref: "artifact:art-pass-2",
        },
      ],
      omitted_count: 0,
    };

    const onExplore = vi.fn();
    render(() => <VerificationSummaryBlock summary={summary} onExplore={onExplore} />);

    expect(screen.getByTestId("verification-summary-decision").textContent).toBe("Verified");
    const primary = screen.getByTestId("verification-primary-attempt");
    expect(primary.textContent).toContain("approved full gate");
    expect(within(primary).getByTestId("verification-attempt-status").textContent).toBe("Passed");

    const blockedGroup = screen.getByTestId("verification-blocked-or-running");
    expect(blockedGroup.textContent).toContain("Blocked or running");
    expect(blockedGroup.textContent).not.toContain("Later attempts");
    expect(blockedGroup.textContent).toContain("initial blocked attempt");
    expect(blockedGroup.textContent).toContain("Refusal: APPROVAL_REQUIRED");

    // Blocked attempt has no tool_call_id and no artifact detail_ref, so no link is rendered
    expect(within(blockedGroup).queryByTestId("verification-attempt-reveal")).toBeNull();
    expect(within(blockedGroup).queryByTestId("verification-attempt-detail")).toBeNull();

    // Artifact detail_ref resolves to kind:artifact ref:<id>
    fireEvent.click(within(primary).getByTestId("verification-attempt-detail"));
    expect(onExplore).toHaveBeenCalledWith("kind:artifact ref:art-pass-2");
  });

  it("prevents a current rev2 passing attempt from winning the primary slot of a failed rev1 objective", () => {
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-ci",
        subject: "Full CI gate",
        version: "rev:1",
        decision: "failed",
        reason: "Failed on rev:1",
      },
      attempts: [
        {
          check_ref: "call-rev2-exact",
          display_name: "./task check (rev:2)",
          objective_id: "obj-ci",
          observed_version: "rev:2",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "current",
          coverage: "declared_objective",
        },
        {
          check_ref: "call-rev2-related",
          display_name: "targeted check (rev:2)",
          objective_id: "obj-ci",
          observed_version: "rev:2",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "current",
          coverage: "related_attempt",
        },
      ],
      omitted_count: 0,
    };

    render(() => <VerificationSummaryBlock summary={summary} />);

    expect(screen.getByTestId("verification-summary-decision").textContent).toBe("Failed");
    expect(screen.queryByTestId("verification-primary-attempt")).toBeNull();
    const related = screen.getByTestId("verification-related-checks");
    expect(within(related).getAllByTestId("verification-attempt")).toHaveLength(2);
    expect(related.textContent).toContain("Version rev:2");
  });

  it("hides all links when tool_call_id is absent and detail_ref is not an artifact ref", () => {
    const onExplore = vi.fn();
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-check",
        subject: "Unit suite",
        decision: "verified",
      },
      attempts: [
        {
          check_ref: "child-program-id-99",
          display_name: "child program without tool_call_id",
          objective_id: "obj-check",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "declared_objective",
          detail_ref: "output:program-source:469f5b0c",
        },
        {
          check_ref: "child-program-id-100",
          display_name: "run with tool-output ref only",
          objective_id: "obj-check",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "related_attempt",
          detail_ref: "tool-output/scoped-3.log",
        },
        {
          check_ref: "child-program-id-101",
          display_name: "run without detail_ref",
          objective_id: "obj-check",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "related_attempt",
        },
        {
          check_ref: "child-program-id-102",
          display_name: "run with empty artifact prefix",
          objective_id: "obj-check",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "related_attempt",
          detail_ref: "artifact:",
        },
        {
          check_ref: "child-program-id-103",
          display_name: "run with whitespace in artifact ref",
          objective_id: "obj-check",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "related_attempt",
          detail_ref: "artifact:bad ref",
        },
      ],
      omitted_count: 0,
    };

    render(() => (
      <div class="den-chat-stream" data-session-id="sess-1">
        <VerificationSummaryBlock
          summary={summary}
          sessionId="sess-1"
          revealSessionId="sess-1"
          onExplore={onExplore}
        />
      </div>
    ));

    expect(screen.queryByTestId("verification-attempt-reveal")).toBeNull();
    expect(screen.queryByTestId("verification-attempt-detail")).toBeNull();
    expect(onExplore).not.toHaveBeenCalled();
  });

  it("resolves artifact detail_ref through Den Search DSL linting and openSearchHit", () => {
    const onExplore = vi.fn();
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-artifact",
        subject: "Home page capture",
        decision: "verified",
      },
      attempts: [
        {
          check_ref: "call-artifact-42",
          display_name: "capture home page",
          objective_id: "obj-artifact",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "declared_objective",
          detail_ref: "artifact:art-42",
        },
      ],
      omitted_count: 0,
    };

    render(() => (
      <VerificationSummaryBlock
        summary={summary}
        sessionId="sess-1"
        onExplore={onExplore}
      />
    ));

    fireEvent.click(screen.getByTestId("verification-attempt-detail"));
    expect(onExplore).toHaveBeenCalledTimes(1);
    const artifactQuery = onExplore.mock.calls[0]?.[0] as string;
    expect(artifactQuery).toBe("session:sess-1 kind:artifact ref:art-42");
    expect(lintSearchQuery(artifactQuery)).toBeNull();
    const artifactFilters = queryFilterOccurrences(artifactQuery);
    expect(artifactFilters.map((f) => `${f.field}:${f.value}`)).toEqual([
      "session:sess-1",
      "kind:artifact",
      "ref:art-42",
    ]);
    const persistedArtifactHit: SearchHit = {
      hit_id: "hit-art-42",
      title: "Home page capture",
      project_id: "proj-1",
      hit_kind: "artifact",
      source: "artifact",
      session_id: "sess-1",
      source_ref: "art-42",
      snippet: "Home page capture",
      created_at: "2026-12-12T00:00:00Z",
    };
    expect(persistedArtifactHit.source_ref).toBe("art-42");
    const artifactNav: SearchHit[] = [];
    openSearchHit(persistedArtifactHit, (hit) => artifactNav.push(hit));
    expect(artifactNav).toEqual([persistedArtifactHit]);
  });

  it("distinguishes exit_code 0 from unsatisfied assertion, running attempts, and omitted_count", () => {
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-oauth",
        subject: "OAuth callback journey",
        decision: "unverified",
      },
      attempts: [
        {
          check_ref: "call-launcher",
          display_name: "launch playbook",
          objective_id: "obj-oauth",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "unverifiable",
          exit_code: 0,
          assertion_satisfied: false,
          source_match: "current",
          coverage: "declared_objective",
        },
        {
          check_ref: "call-live",
          display_name: "background suite",
          objective_id: "obj-oauth",
          run_disposition: "exact",
          execution_state: "running",
          source_match: "unknown",
          coverage: "declared_objective",
        },
      ],
      omitted_count: 2,
    };

    render(() => <VerificationSummaryBlock summary={summary} />);

    const primary = screen.getByTestId("verification-primary-attempt");
    expect(primary.textContent).toContain("Exit 0");
    expect(primary.textContent).toContain("Assertion not satisfied");

    const blockedOrRunning = screen.getByTestId("verification-blocked-or-running");
    const runningRow = within(blockedOrRunning).getByTestId("verification-attempt");
    expect(runningRow.getAttribute("data-execution-state")).toBe("running");
    expect(runningRow.hasAttribute("data-verdict")).toBe(false);
    expect(within(runningRow).getByTestId("verification-attempt-status").textContent).toBe("Running");
    expect(runningRow.textContent).toContain("Source unknown");

    expect(screen.getByTestId("verification-omitted-count").textContent).toContain(
      "2 additional checks not shown.",
    );
  });

  it("renders multiple objectives with distinct subject, observed_version, and objective_decision", () => {
    const summary: CompletionReportVerificationSummary = {
      requested_check: {
        objective_id: "obj-1",
        subject: "Full PDF export",
        version: "v2",
        decision: "failed",
      },
      attempts: [
        {
          check_ref: "call-1",
          display_name: "export all pages",
          objective_id: "obj-1",
          observed_version: "v2",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "failed",
          exit_code: 1,
          source_match: "current",
          coverage: "declared_objective",
        },
        {
          check_ref: "call-2",
          display_name: "export cover page",
          objective_id: "obj-2",
          subject: "Cover page PDF",
          observed_version: "v2-cover",
          objective_decision: "verified",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          assertion_satisfied: true,
          source_match: "current",
          coverage: "declared_objective",
        },
      ],
      omitted_count: 1,
    };

    render(() => <VerificationSummaryBlock summary={summary} />);

    const related = screen.getByTestId("verification-related-checks");
    expect(related.textContent).toContain("Cover page PDF");
    expect(related.textContent).toContain("Objective: verified");
    expect(related.textContent).toContain("Version v2-cover");
    expect(screen.getByTestId("verification-omitted-count").textContent).toContain(
      "1 additional check not shown.",
    );
  });

  it("uses the heading 'Checks run' when there is no requested_check and only undeclared observations", () => {
    const summary: CompletionReportVerificationSummary = {
      attempts: [
        {
          check_ref: "call-obs-1",
          display_name: "go test ./internal/foo",
          run_disposition: "observation",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "undeclared",
        },
      ],
      omitted_count: 0,
    };

    render(() => <VerificationSummaryBlock summary={summary} />);

    expect(screen.getByTestId("verification-summary-heading").textContent).toBe("Checks run");
    expect(screen.queryByTestId("verification-requested-check")).toBeNull();
    expect(screen.getByTestId("verification-related-checks").textContent).toContain(
      "go test ./internal/foo",
    );
  });

  it("omits rendering when summary has no requested_check, attempts, or omitted_count", () => {
    const summary: CompletionReportVerificationSummary = {
      attempts: [],
      omitted_count: 0,
    };

    render(() => <VerificationSummaryBlock summary={summary} />);

    expect(screen.queryByTestId("verification-summary")).toBeNull();
  });

  it("focuses the real mounted tool target on reveal, warns when missing, and omits Show in chat for check_ref-only attempts", async () => {
    const summary: CompletionReportVerificationSummary = {
      attempts: [
        {
          check_ref: "call-parent-local",
          tool_call_id: "call-parent-local",
          display_name: "go test ./internal/parent",
          run_disposition: "observation",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "undeclared",
        },
        {
          check_ref: "call-missing",
          tool_call_id: "call-missing",
          display_name: "go test ./internal/missing",
          run_disposition: "observation",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "undeclared",
        },
        {
          check_ref: "call-child-ref-only",
          display_name: "go test ./internal/child",
          run_disposition: "observation",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "undeclared",
        },
      ],
      omitted_count: 0,
    };

    const controller = createTranscriptViewportController({ sessionId: () => "sess-real-focus" });
    const release = registerTranscriptViewport(controller);
    let streamEl!: HTMLElement;
    vi.spyOn(controller, "revealAnchor").mockImplementation(async (anchor): Promise<TranscriptRevealResult> =>
      streamEl.querySelector(`[data-tool-call-id="${anchor.anchorId}"]`) ? "revealed" : "missing",
    );
    const ensureVisible = vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});
    const publish = vi.fn();

    try {
      const { container } = render(() => (
        <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish }}>
          <div class="den-chat-stream" data-session-id="sess-real-focus">
            <div data-msg-id="m-parent-1">
              <div data-tool-call-id="call-parent-local" data-testid="real-parent-tool-target">
                parent tool output
              </div>
            </div>
            <VerificationSummaryBlock
              summary={summary}
              sessionId="sess-real-focus"
              revealSessionId="sess-real-focus"
            />
          </div>
        </NoticeReporterProvider>
      ));
      streamEl = container.querySelector<HTMLElement>(".den-chat-stream")!;
      controller.attachStream(streamEl);

      // check_ref-only attempt stays visible with no Show in chat button.
      expect(screen.getByText("go test ./internal/child")).toBeTruthy();
      expect(screen.queryByRole("button", { name: "Show go test ./internal/child in chat" })).toBeNull();

      // A missing target keeps focus on the button and publishes a warning.
      const missingBtn = screen.getByRole("button", { name: "Show go test ./internal/missing in chat" });
      missingBtn.focus();
      fireEvent.click(missingBtn);
      await waitFor(() =>
        expect(publish).toHaveBeenCalledWith(
          expect.objectContaining({
            severity: "warning",
            title: "Could not locate verification call",
          }),
        ),
      );
      expect(document.activeElement).toBe(missingBtn);
      expect(ensureVisible).not.toHaveBeenCalled();

      // Mounted parent target receives actual terminal focus and ensureVisible.
      const liveBtn = screen.getByRole("button", { name: "Show go test ./internal/parent in chat" });
      fireEvent.click(liveBtn);
      const target = screen.getByTestId("real-parent-tool-target");
      await waitFor(() => expect(document.activeElement).toBe(target));
      expect(target.tabIndex).toBe(-1);
      expect(ensureVisible).toHaveBeenCalledWith(target, expect.objectContaining({ align: "start" }));
    } finally {
      release();
    }
  });

  it("suppresses stale reveal warning on session switch or unmount and handles controller rejection", async () => {
    const summary: CompletionReportVerificationSummary = {
      attempts: [
        {
          check_ref: "call-deferred",
          tool_call_id: "call-deferred",
          display_name: "go test ./internal/deferred",
          run_disposition: "observation",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "undeclared",
        },
      ],
      omitted_count: 0,
    };

    // 1. Session switch before deferred reveal settles suppresses stale warning.
    let finishReveal: (result: TranscriptRevealResult) => void = () => {
      throw new Error("Expected a pending jump");
    };
    const controllerA = createTranscriptViewportController({ sessionId: () => "sess-switch-a" });
    const releaseA = registerTranscriptViewport(controllerA);
    vi.spyOn(controllerA, "revealAnchor").mockImplementation(
      () => new Promise<TranscriptRevealResult>((resolve) => { finishReveal = resolve; }),
    );
    const publishSwitch = vi.fn();
    const [sessionId, setSessionId] = createSignal("sess-switch-a");
    try {
      const view = render(() => (
        <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: publishSwitch }}>
          <div class="den-chat-stream" data-session-id={sessionId()}>
            <VerificationSummaryBlock
              summary={summary}
              sessionId={sessionId()}
              revealSessionId={sessionId()}
            />
          </div>
        </NoticeReporterProvider>
      ));
      controllerA.attachStream(view.container.querySelector<HTMLElement>(".den-chat-stream")!);
      fireEvent.click(screen.getByRole("button", { name: "Show go test ./internal/deferred in chat" }));
      setSessionId("sess-switch-b");
      finishReveal("missing");
      await Promise.resolve();
      await Promise.resolve();
      expect(publishSwitch).not.toHaveBeenCalled();
      view.unmount();
    } finally {
      releaseA();
    }

    // 2. Controller rejection surfaces warning using captured display name when still current.
    const controllerB = createTranscriptViewportController({ sessionId: () => "sess-reject" });
    const releaseB = registerTranscriptViewport(controllerB);
    vi.spyOn(controllerB, "revealAnchor").mockRejectedValue(new Error("viewport unavailable"));
    const publishReject = vi.fn();
    try {
      const view = render(() => (
        <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: publishReject }}>
          <div class="den-chat-stream" data-session-id="sess-reject">
            <VerificationSummaryBlock
              summary={summary}
              sessionId="sess-reject"
              revealSessionId="sess-reject"
            />
          </div>
        </NoticeReporterProvider>
      ));
      controllerB.attachStream(view.container.querySelector<HTMLElement>(".den-chat-stream")!);
      fireEvent.click(screen.getByRole("button", { name: "Show go test ./internal/deferred in chat" }));
      await waitFor(() =>
        expect(publishReject).toHaveBeenCalledWith(
          expect.objectContaining({
            severity: "warning",
            title: "Could not locate verification call",
          }),
        ),
      );
      view.unmount();
    } finally {
      releaseB();
    }
  });
});
