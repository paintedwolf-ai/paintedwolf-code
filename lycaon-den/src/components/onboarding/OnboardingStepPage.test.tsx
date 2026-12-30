import { render, screen } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { OnboardingStepPage } from "./OnboardingStepPage.tsx";

afterEach(() => {
  vi.restoreAllMocks();
});

describe("OnboardingStepPage", () => {
  it("reveals the step page after paint under ordinary motion", () => {
    const frames: FrameRequestCallback[] = [];
    vi.spyOn(window, "matchMedia").mockImplementation((query: string) => ({
      matches: false,
      media: query,
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    }));
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      frames.push(cb);
      return frames.length;
    });

    render(() => (
      <OnboardingStepPage data-testid="onboarding-step" aria-labelledby="step-title">
        <h1 id="step-title">Setup</h1>
      </OnboardingStepPage>
    ));

    const section = screen.getByTestId("onboarding-step");
    expect(section.classList.contains("onboarding-gate__page--open")).toBe(false);

    while (frames.length > 0) {
      const cb = frames.shift()!;
      cb(16);
    }

    expect(section.classList.contains("onboarding-gate__page--open")).toBe(true);
  });
});
