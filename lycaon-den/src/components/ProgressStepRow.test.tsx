import { describe, expect, it } from "vitest";
import { render, screen } from "@solidjs/testing-library";
import type { ProgressStep } from "../api/types.ts";
import { ProgressStepRow } from "./ProgressStepRow.tsx";

describe("ProgressStepRow", () => {
  it("shows work state and failed verification separately on a done row", () => {
    const step: ProgressStep = {
      state: "done",
      label: "Run full CI gate",
      verification: {
        status: "failed",
        subject: "Full CI gate",
        version: "rev-1",
        reason: "Exit 255",
        receipt_id: "call-1",
      },
    };

    render(() => (
      <ul>
        <ProgressStepRow step={step} />
      </ul>
    ));

    const item = screen.getByTestId("progress-strip-item");
    expect(item.getAttribute("data-state")).toBe("done");
    expect(item.getAttribute("data-verification")).toBe("failed");
    expect(item.textContent).toContain("✓");
    expect(item.textContent).toContain("Run full CI gate");

    const badge = screen.getByTestId("progress-step-verification");
    expect(badge.textContent).toBe("Failed");
    expect(badge.getAttribute("data-verification-status")).toBe("failed");
    expect(badge.getAttribute("aria-label")).toBe("Verification: failed");
    expect(badge.getAttribute("data-tip")).toBe("Full CI gate · rev-1 · Exit 255 · call-1");
  });

  it("shows verified badge with metadata tooltip when verification passed", () => {
    const step: ProgressStep = {
      state: "done",
      label: "Verify OAuth journey",
      verification: {
        status: "verified",
        subject: "OAuth callback",
        receipt_id: "call-2",
      },
    };

    render(() => (
      <ul>
        <ProgressStepRow step={step} />
      </ul>
    ));

    const badge = screen.getByTestId("progress-step-verification");
    expect(badge.textContent).toBe("Verified");
    expect(badge.getAttribute("data-verification-status")).toBe("verified");
    expect(badge.getAttribute("data-tip")).toBe("OAuth callback · call-2");
  });

  it("omits verification badge when step has no verification field", () => {
    const step: ProgressStep = {
      state: "pending",
      label: "Write docs",
    };

    render(() => (
      <ul>
        <ProgressStepRow step={step} />
      </ul>
    ));

    const item = screen.getByTestId("progress-strip-item");
    expect(item.getAttribute("data-state")).toBe("pending");
    expect(item.hasAttribute("data-verification")).toBe(false);
    expect(screen.queryByTestId("progress-step-verification")).toBeNull();
  });
});
