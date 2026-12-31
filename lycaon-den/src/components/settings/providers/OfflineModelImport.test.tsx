import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";

const runtime = vi.hoisted(() => ({
  tauri: false,
  nativePathDialog: vi.fn(),
}));

vi.mock("../../../platform/runtime.ts", () => ({
  isTauriRuntime: () => runtime.tauri,
}));

vi.mock("../../../platform/files/native-path-dialog.ts", () => ({
  nativePathDialog: (...args: unknown[]) => runtime.nativePathDialog(...args),
}));

import { OfflineModelImport } from "./OfflineModelImport.tsx";

afterEach(() => {
  cleanup();
  runtime.tauri = false;
  runtime.nativePathDialog.mockReset();
});

describe("OfflineModelImport", () => {
  it("passes entered bundle paths without trimming leading or trailing spaces", () => {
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

    fireEvent.input(input, { target: { value: " /models/work " } });
    flush();
    expect(submit.disabled).toBe(false);
    fireEvent.click(submit);
    expect(onImport).toHaveBeenCalledExactlyOnceWith(" /models/work ");
  });

  it("passes the exact native dialog path through onImport and reports dialog errors", async () => {
    runtime.tauri = true;
    runtime.nativePathDialog.mockResolvedValueOnce({ path: " /native/model.pwmodel " });
    const onImport = vi.fn<(_path: string) => Promise<void>>().mockResolvedValue(undefined);
    const onFailure = vi.fn();
    render(() => (
      <OfflineModelImport busy={false} onImport={onImport} onFailure={onFailure} />
    ));

    fireEvent.click(screen.getByRole("button", { name: "Choose archive…" }));
    await Promise.resolve();
    await Promise.resolve();
    expect(onImport).toHaveBeenCalledExactlyOnceWith(" /native/model.pwmodel ");

    runtime.nativePathDialog.mockRejectedValueOnce(new Error("picker failed"));
    fireEvent.click(screen.getByRole("button", { name: "Choose folder…" }));
    await Promise.resolve();
    await Promise.resolve();
    expect(onFailure).toHaveBeenCalledWith("picker failed");
  });
});
