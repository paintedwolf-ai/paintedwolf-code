import { describe, expect, it, vi } from "vitest";
import { fireEvent, render } from "@solidjs/testing-library";
import { NoFolderBanner } from "./NoFolderBanner.tsx";

describe("NoFolderBanner", () => {
  it("renders locked copy and fires Add folder / dismiss", () => {
    const onAddFolder = vi.fn();
    const onDismiss = vi.fn();
    const { getByTestId } = render(() => (
      <NoFolderBanner onAddFolder={onAddFolder} onDismiss={onDismiss} />
    ));

    expect(getByTestId("nofolder-banner")).toBeTruthy();

    fireEvent.click(getByTestId("nofolder-add"));
    expect(onAddFolder).toHaveBeenCalledTimes(1);
    expect(onDismiss).not.toHaveBeenCalled();

    fireEvent.click(getByTestId("nofolder-dismiss"));
    expect(onDismiss).toHaveBeenCalledTimes(1);
    expect(onAddFolder).toHaveBeenCalledTimes(1);
  });
});
