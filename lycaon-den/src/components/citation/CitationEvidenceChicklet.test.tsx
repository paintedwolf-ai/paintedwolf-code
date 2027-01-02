import { flush } from "solid-js";
import { disclosureToggle, isDisclosureOpen, expectSameCollapsedFace } from "../../test/transcript-disclosure-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { CitationEvidenceChicklet } from "./CitationEvidenceChicklet.tsx";
import { createNoticeReporter, NoticeProvider } from "../../notices/notice-reporter.tsx";
import {
  createTranscriptViewportController,
  registerTranscriptViewport,
} from "../../chat/transcript/presentation/transcript-viewport.ts";

describe("CitationEvidenceChicklet", () => {
  it("starts collapsed and expands to the worker-drawer evidence panel", () => {
    render(() => (
      <CitationEvidenceChicklet
        grounding={{
          traced: true,
          checks: [
            {
              id: "path_citations",
              label: "Path citations",
              status: "passed" as const,
              kind: "citation" as const,
              summary: "1 citation(s) matched leg evidence",
              matched: ["`engine.py`"],
            },
          ],
        }}
      />
    ));
    expect(screen.getByTestId("citation-evidence-chicklet")).toBeTruthy();
    const details = screen.getByTestId("citation-evidence-chicklet") as HTMLElement;
    expect(isDisclosureOpen(details)).toBe(false);

    flush(() => disclosureToggle(details).click());
    expect(isDisclosureOpen(details)).toBe(true);
    expect(screen.getByTestId("citation-grounding-panel")).toBeTruthy();
    expect(screen.getByText("Path citations")).toBeTruthy();
    expect(screen.getByText("1 citation(s) matched leg evidence")).toBeTruthy();
    expect(
      screen.getByTestId("citation-evidence-chicklet-panel").classList.contains(
        "den-worker-transcript-evidence",
      ),
    ).toBe(true);
  });

  it("uses the shared measured open/close animation", async () => {
    render(() => (
      <CitationEvidenceChicklet
        grounding={{
          traced: true,
          checks: [
            {
              id: "path_citations",
              label: "Path citations",
              status: "passed" as const,
              kind: "citation" as const,
              summary: "1 citation(s) matched leg evidence",
              matched: ["`engine.py`"],
            },
          ],
        }}
      />
    ));

    const details = screen.getByTestId(
      "citation-evidence-chicklet",
    ) as HTMLElement;
    const summary = disclosureToggle(details);
    const animations: Animation[] = [];
    Object.defineProperty(details, "scrollHeight", { value: 180 });
    details.getBoundingClientRect = () =>
      ({ height: isDisclosureOpen(details) ? 180 : 24 }) as DOMRect;
    summary.getBoundingClientRect = () => ({ height: 24 }) as DOMRect;
    details.animate = vi.fn(() => {
      const animation = {
        cancel: vi.fn(),
        onfinish: null,
      } as unknown as Animation;
      animations.push(animation);
      return animation;
    });

    flush(() => summary.click());
    await Promise.resolve();
    expect(isDisclosureOpen(details)).toBe(true);
    expect(details.dataset.animating).toBe("true");
    expect(details.style.overflow).toBe("hidden");
    const expectedClip = document.createElement("div").style;
    expectedClip.clipPath = `inset(0 round ${details.style.borderRadius})`;
    expect(expectedClip.clipPath).not.toBe("");
    expect(details.style.clipPath).toBe(expectedClip.clipPath);
    expect(details.animate).toHaveBeenLastCalledWith(
      { height: ["24px", "180px"] },
      expect.objectContaining({ duration: 240, fill: "forwards" }),
    );

    animations[0]!.onfinish?.call(
      animations[0]!,
      new Event("finish") as AnimationPlaybackEvent,
    );
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));

    flush(() => summary.click());
    await Promise.resolve();
    expect(isDisclosureOpen(details)).toBe(true);
    expect(details.dataset.closing).toBe("true");
    expect(details.dataset.animating).toBe("true");
    expect(details.style.overflow).toBe("hidden");
    expect(details.animate).toHaveBeenLastCalledWith(
      { height: ["180px", "24px"] },
      expect.objectContaining({ duration: 240, fill: "forwards" }),
    );
  });

  it("does not render when every check was vacuous", () => {
    render(() => (
      <CitationEvidenceChicklet
        grounding={{
          traced: true,
          checks: [
            {
              id: "typed_citations",
              label: "Typed citations",
              status: "passed" as const,
              kind: "citation" as const,
              vacuous: true,
              summary: "No typed citations in synthesis report",
            },
          ],
        }}
      />
    ));
    expect(screen.queryByTestId("citation-evidence-chicklet")).toBeNull();
  });

  it("renders when synthesis cited_evidence is populated", () => {
    render(() => (
      <CitationEvidenceChicklet
        grounding={{
          traced: true,
          cited_evidence: [{ handle: "read#1", path: "src/a.go", line: 12, excerpt: "fn main" }],
          checks: [
            {
              id: "cited_evidence",
              label: "Leg evidence citations",
              status: "passed" as const,
              kind: "citation" as const,
              summary: "1 citation(s) matched leg union ledger",
              matched: ["src/a.go:12"],
            },
          ],
        }}
      />
    ));
    expect(screen.getByTestId("citation-evidence-chicklet")).toBeTruthy();
  });

  it("does not render when every check is vacuous", () => {
    render(() => (
      <CitationEvidenceChicklet
        grounding={{
          traced: true,
          checks: [
            {
              id: "path_citations",
              label: "Path citations",
              status: "passed" as const,
              kind: "citation" as const,
              vacuous: true,
              summary: "No path citations in prose",
            },
          ],
        }}
      />
    ));
    expect(screen.queryByTestId("citation-evidence-chicklet")).toBeNull();
  });

  it("renders checks after sources when expanded, omits internal bookkeeping, and notifies when a check call is missing", async () => {
    const reporter = createNoticeReporter();
    const publishSpy = vi.spyOn(reporter, "publish");
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const release = registerTranscriptViewport(controller);
    vi.spyOn(controller, "revealAnchor").mockResolvedValue("missing");
    try {
      const { container } = render(() => (
        <NoticeProvider reporter={reporter}>
          <div class="den-chat-stream" data-session-id="s1">
            <CitationEvidenceChicklet
              grounding={{
                traced: true,
                checks: [
                  {
                    id: "path_citations",
                    label: "Path citations",
                    status: "passed" as const,
                    kind: "citation" as const,
                    summary: "1 citation(s) matched leg evidence",
                    matched: ["`engine.py`"],
                  },
                ],
              }}
              verificationSummary={{
                requested_check: {
                  objective_id: "obj-1",
                  subject: "Unit suite",
                  version: "rev-abc123",
                  decision: "failed",
                },
                attempts: [
                  {
                    check_ref: "call-1",
                    tool_call_id: "call-1",
                    display_name: "go test ./...",
                    run_disposition: "exact",
                    execution_state: "executed",
                    observed_verdict: "passed",
                    observed_version: "rev-abc123",
                    assertion_satisfied: true,
                    source_match: "unknown",
                    stale_reason: "watcher_lag",
                    coverage: "declared_objective",
                  },
                  {
                    check_ref: "call-2",
                    display_name: "docker test",
                    run_disposition: "related",
                    execution_state: "unstarted",
                    refusal_code: "CAPABILITY_REFUSED",
                    source_match: "current",
                    coverage: "declared_objective",
                  },
                  {
                    check_ref: "call-3",
                    display_name: "long suite",
                    run_disposition: "related",
                    execution_state: "running",
                    source_match: "current",
                    coverage: "declared_objective",
                  },
                  {
                    check_ref: "call-4",
                    display_name: "skipped suite",
                    run_disposition: "related",
                    execution_state: "executed",
                    observed_verdict: "skipped",
                    source_match: "current",
                    coverage: "declared_objective",
                  },
                  {
                    check_ref: "call-5",
                    display_name: "stopped suite",
                    run_disposition: "related",
                    execution_state: "executed",
                    observed_verdict: "unverifiable",
                    source_match: "current",
                    coverage: "declared_objective",
                  },
                ],
                omitted_count: 2,
              }}
              sessionId="s1"
              revealSessionId="s1"
            />
          </div>
        </NoticeProvider>
      ));
      controller.attachStream(container.querySelector<HTMLElement>(".den-chat-stream")!);

      const details = screen.getByTestId("citation-evidence-chicklet") as HTMLElement;
      flush(() => disclosureToggle(details).click());

      const checks = screen.getByTestId("citation-evidence-checks");
      const rows = screen.getAllByTestId("citation-check-row");
      expect(rows).toHaveLength(5);
      expect(rows.map((r) => r.getAttribute("data-tone"))).toEqual([
        "passed",
        "blocked",
        "running",
        "skipped",
        "unverifiable",
      ]);
      expect(checks.textContent).not.toContain("rev-abc123");
      expect(checks.textContent).not.toContain("CAPABILITY_REFUSED");
      expect(checks.textContent).not.toContain("watcher_lag");
      expect(screen.getByTestId("citation-checks-omitted")).toBeTruthy();

      fireEvent.click(screen.getByTestId("citation-check-reveal"));
      await waitFor(() => {
        expect(publishSpy).toHaveBeenCalledWith(
          expect.objectContaining({ severity: "warning" }),
        );
      });
    } finally {
      release();
    }
  });

  it("does not render when verificationSummary is present without traceable grounding", () => {
    render(() => (
      <CitationEvidenceChicklet
        grounding={undefined}
        verificationSummary={{
          attempts: [
            {
              check_ref: "call-1",
              display_name: "go test ./...",
              run_disposition: "observation",
              execution_state: "executed",
              observed_verdict: "passed",
              source_match: "current",
              coverage: "undeclared_observation",
            },
          ],
          omitted_count: 0,
        }}
      />
    ));
    expect(screen.queryByTestId("citation-evidence-chicklet")).toBeNull();
  });
});

describe("CitationEvidenceChicklet under the WebKitGTK AT-SPI workaround", () => {
  it("shows the same collapsed evidence", async () => {
    await expectSameCollapsedFace(() => {
      const view = render(() => (
        <CitationEvidenceChicklet
          grounding={{
            traced: true,
            checks: [{ id: "path_citations", label: "Path citations", status: "passed" as const, kind: "citation" as const, summary: "1 citation(s) matched leg evidence", matched: ["`engine.py`"] }],
          }}
        />
      ));
      return { card: () => view.container.querySelector('[data-testid="citation-evidence-chicklet"]'), unmount: view.unmount };
    });
  });
});
