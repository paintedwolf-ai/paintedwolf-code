import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { OfflineModelImport } from "./OfflineModelImport.tsx";

afterEach(cleanup);

describe("OfflineModelImport", () => {
  it("passes entered bundle paths without trimming trailing spaces", () => {
    const onImport = vi.fn<(_path: string) => Promise<void>>().mockResolvedValue(undefined);
    render(() => (
      <OfflineModelImport busy={false} onImport={onImport} onFailure={vi.fn()} />
    ));

    const input = screen.getByLabelText("Bundle file or folder");
    const submit = screen.getByRole("button", { name: "Import bundle" }) as HTMLButtonElement;
    expect(submit.disabled).toBe(true);

    fireEvent.input(input, { target: { value: "   " } });
    flush();
    expect(submit.disabled).toBe(true);

    fireEvent.input(input, { target: { value: "/models/work " } });
    flush();
    expect(submit.disabled).toBe(false);
    fireEvent.click(submit);
    expect(onImport).toHaveBeenCalledExactlyOnceWith("/models/work ");
  });
});
