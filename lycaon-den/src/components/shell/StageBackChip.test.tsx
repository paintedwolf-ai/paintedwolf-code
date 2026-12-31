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

/** Wait for any async `import("@tauri-apps/api/window").then(...)` drag dispatch to settle. */
async function flushDragAdapter(): Promise<void> {
  await import("@tauri-apps/api/window");
  await new Promise((resolve) => setTimeout(resolve, 0));
}

// Exercises the JS pointer threshold and Tauri startDragging dispatch seam in jsdom (not native OS window dragging).
describe("StageBackChip", () => {
  it.each([
    ["stationary click", 0],
    ["sub-threshold press", 4],
  ])("navigates on a %s without starting a drag", async (_label, dy) => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, dy);
    fireEvent.click(button);
    await flushDragAdapter();
    expect(onBack).toHaveBeenCalledOnce();
    expect(startDragging).not.toHaveBeenCalled();
    expect(button.querySelector(".den-stage-back__mark")).toBeNull();
  });

  it("dispatches startDragging without navigating when the press moves past threshold", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30);
    fireEvent.click(button, { detail: 1 });
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(1);
    });
    expect(onBack).not.toHaveBeenCalled();
  });

  it("keeps keyboard activation after a drag without a trailing click", () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30);
    fireEvent.click(button, { detail: 0 });
    expect(onBack).toHaveBeenCalledOnce();
    fireEvent.click(button, { detail: 1 });
    expect(onBack).toHaveBeenCalledTimes(2);
  });

  it("tears down the drag listener on pointercancel before movement", async () => {
    const onBack = vi.fn();
    render(() => <StageBackChip back={{ label: "Back to chat", onBack }} />);
    const button = screen.getByTestId("stage-back");
    pressAndMove(button, 30, { cancel: true });
    fireEvent.click(button);
    await flushDragAdapter();
    expect(startDragging).not.toHaveBeenCalled();
    expect(onBack).toHaveBeenCalledOnce();
  });
});
