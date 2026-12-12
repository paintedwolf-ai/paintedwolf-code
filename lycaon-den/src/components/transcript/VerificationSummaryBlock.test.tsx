import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, within } from "@solidjs/testing-library";
import type { CompletionReportVerificationSummary } from "../../api/types.ts";
import {
  VerificationSummaryBlock,
  resolveVerificationDetailQuery,
} from "./VerificationSummaryBlock.tsx";

describe("VerificationSummaryBlock", () => {
  it("renders mixed outcomes (A1): failed requested check first, blocked rerun separately without verdict, then scoped pass", () => {
    const onExplore = vi.fn();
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
          display_name: "./task check",
          objective_id: "obj-ci",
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
          check_ref: "call-rerun-2",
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

    render(() => (
      <VerificationSummaryBlock summary={summary} onExplore={onExplore} />
    ));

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

    // Primary executed attempt
    const primary = within(requested).getByTestId("verification-primary-attempt");
    expect(within(primary).getByTestId("verification-attempt-status").textContent).toBe("Failed");
    expect(primary.textContent).toContain("Exit 255");
    expect(primary.textContent).toContain("Assertion not satisfied");

    // Blocked pre-spawn rerun must not display an executed verdict
    const blockedRow = within(blockedGroup).getByTestId("verification-attempt");
    expect(blockedRow.getAttribute("data-execution-state")).toBe("unstarted");
    expect(blockedRow.hasAttribute("data-verdict")).toBe(false);
    expect(within(blockedRow).getByTestId("verification-attempt-status").textContent).toBe("Blocked");
    expect(blockedRow.textContent).toContain("Refusal: SANDBOX_DENIED");
    expect(blockedRow.textContent).not.toContain("Passed");
    expect(blockedRow.textContent).not.toContain("Failed");

    // Scoped pass stays in related checks
    const relatedRow = within(relatedGroup).getByTestId("verification-attempt");
    expect(within(relatedRow).getByTestId("verification-attempt-status").textContent).toBe("Passed");
    expect(relatedRow.textContent).toContain("Scoped");

    // Opening detail_ref resolves host-supplied output:/receipt: via ref: and tool-output/ via path:
    fireEvent.click(within(primary).getByTestId("verification-attempt-detail"));
    expect(onExplore).toHaveBeenCalledWith("ref:output:program:full-1");

    fireEvent.click(within(blockedRow).getByTestId("verification-attempt-detail"));
    expect(onExplore).toHaveBeenCalledWith("ref:receipt:refused-2");

    fireEvent.click(within(relatedRow).getByTestId("verification-attempt-detail"));
    expect(onExplore).toHaveBeenCalledWith("path:tool-output/scoped-3.log");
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

    // Blocked attempt has no detail_ref, so no detail link is rendered for it
    expect(within(blockedGroup).queryByTestId("verification-attempt-detail")).toBeNull();

    // Artifact detail_ref resolves to ref:<id>
    fireEvent.click(within(primary).getByTestId("verification-attempt-detail"));
    expect(onExplore).toHaveBeenCalledWith("ref:art-pass-2");
  });

  it("hides detail links when detail_ref is absent or unsupported even if check_ref is set", () => {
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
          display_name: "run without detail_ref",
          objective_id: "obj-check",
          run_disposition: "exact",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "declared_objective",
        },
        {
          check_ref: "child-program-id-100",
          display_name: "run with unsupported detail_ref",
          objective_id: "obj-check",
          run_disposition: "related",
          execution_state: "executed",
          observed_verdict: "passed",
          exit_code: 0,
          source_match: "current",
          coverage: "related_attempt",
          detail_ref: "unknown-scheme:abc",
        },
      ],
      omitted_count: 0,
    };

    render(() => <VerificationSummaryBlock summary={summary} onExplore={onExplore} />);

    expect(screen.queryByTestId("verification-attempt-detail")).toBeNull();
    expect(resolveVerificationDetailQuery(undefined)).toBeUndefined();
    expect(resolveVerificationDetailQuery("unknown-scheme:abc")).toBeUndefined();
    expect(resolveVerificationDetailQuery("output:")).toBeUndefined();
    expect(resolveVerificationDetailQuery("artifact:")).toBeUndefined();
    expect(resolveVerificationDetailQuery("tool-output/")).toBeUndefined();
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
});
