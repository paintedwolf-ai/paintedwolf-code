import { fireEvent, render, screen } from "@solidjs/testing-library";
import { beforeEach, describe, expect, it, vi } from "vitest";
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

beforeEach(() => {
  startDragging.mockClear();
});

// Exercises the JS pointer threshold and Tauri startDragging dispatch seam in jsdom (not native OS window dragging).
describe("StageBackChip", () => {
  it("navigates on a tap or sub-threshold press without starting a drag", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 4);
    fireEvent.click(button);
    await Promise.resolve();
    expect(onBack).toHaveBeenCalledOnce();
    expect(startDragging).not.toHaveBeenCalled();
    expect(button.querySelector(".den-stage-back__mark")).toBeNull();
  });

  it("dispatches startDragging without navigating when the press moves past threshold", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30);
    fireEvent.click(button);
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(1);
    });
    expect(onBack).not.toHaveBeenCalled();
  });

  it("tears down the drag listener on pointercancel before movement", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30, { cancel: true });
    fireEvent.click(button);
    await Promise.resolve();
    expect(startDragging).not.toHaveBeenCalled();
    expect(onBack).toHaveBeenCalledOnce();
  });
});
