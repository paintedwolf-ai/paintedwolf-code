import { fireEvent, render, screen } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { StageBackChip } from "./StageBackChip.tsx";

const startDragging = vi.fn().mockResolvedValue(undefined);

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  usesCustomWindowChrome: () => true,
}));

vi.mock("@tauri-apps/api/window", () => ({
  getCurrentWindow: () => ({
    startDragging,
  }),
}));

function pressAndMove(
  button: HTMLElement,
  dy: number,
  options?: { cancel?: boolean },
) {
  button.dispatchEvent(
    new MouseEvent("pointerdown", {
      button: 0,
      clientX: 80,
      clientY: 10,
      bubbles: true,
    }),
  );
  if (options?.cancel) {
    window.dispatchEvent(new MouseEvent("pointercancel"));
  }
  if (dy !== 0) {
    window.dispatchEvent(
      new MouseEvent("pointermove", { clientX: 80, clientY: 10 + dy }),
    );
  }
  window.dispatchEvent(new MouseEvent("pointerup"));
}

function pointerClick(button: HTMLElement) {
  fireEvent.click(button, { detail: 1 });
}

function keyboardActivate(button: HTMLElement) {
  fireEvent.click(button, { detail: 0 });
}

beforeEach(() => {
  startDragging.mockReset();
  startDragging.mockResolvedValue(undefined);
});

afterEach(() => {
  vi.restoreAllMocks();
});

// Exercises the JS pointer threshold and Tauri startDragging dispatch seam in jsdom (not native OS window dragging).
describe("StageBackChip", () => {
  it("navigates on a tap or sub-threshold press without starting a drag", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 5);
    pointerClick(button);
    await Promise.resolve();
    expect(onBack).toHaveBeenCalledOnce();
    expect(startDragging).not.toHaveBeenCalled();
    expect(button.querySelector(".den-stage-back__mark")).toBeNull();
  });

  it("dispatches startDragging and suppresses only the trailing pointer click when moved past threshold", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30);
    pointerClick(button);
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(1);
    });
    expect(onBack).not.toHaveBeenCalled();
  });

  it("preserves keyboard activation after a drag that emits no trailing click", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30);
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(1);
    });
    // Native drag ends without a trailing click; subsequent keyboard activation must still fire.
    keyboardActivate(button);
    expect(onBack).toHaveBeenCalledOnce();
    // Suppression state stays cleared for subsequent ordinary pointer clicks.
    pointerClick(button);
    expect(onBack).toHaveBeenCalledTimes(2);
  });

  it("tears down the drag listener on pointercancel before movement", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30, { cancel: true });
    pointerClick(button);
    await Promise.resolve();
    expect(startDragging).not.toHaveBeenCalled();
    expect(onBack).toHaveBeenCalledOnce();
  });

  it("handles rejected native startDragging without an unhandled rejection", async () => {
    const debugSpy = vi.spyOn(console, "debug").mockImplementation(() => {});
    const unhandled: unknown[] = [];
    const onUnhandled = (reason: unknown) => {
      unhandled.push(reason);
    };
    process.on("unhandledRejection", onUnhandled);
    try {
      startDragging.mockRejectedValueOnce(new Error("native drag unavailable"));
      const onBack = vi.fn();
      render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
      const button = screen.getByTestId("stage-back");
      pressAndMove(button, 30);
      await vi.waitFor(() => {
        expect(debugSpy).toHaveBeenCalledTimes(1);
      });
      expect(unhandled).toEqual([]);
      keyboardActivate(button);
      expect(onBack).toHaveBeenCalledOnce();
    } finally {
      process.off("unhandledRejection", onUnhandled);
    }
  });
});
