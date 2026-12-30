import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  nativePathDialog,
  setNativePathDialogBusyForTests,
} from "./native-path-dialog.ts";

const invoke = vi.hoisted(() => vi.fn());
vi.mock("@tauri-apps/api/core", () => ({ invoke }));

describe("nativePathDialog", () => {
  beforeEach(() => {
    setNativePathDialogBusyForTests(false);
    invoke.mockReset();
  });

  it.each(["file_chooser_denied", "file_chooser_unavailable"])(
    "preserves the typed %s condition for the notice rail and releases the latch for a subsequent pick",
    async (code) => {
      let rejectFirst!: (err: unknown) => void;
      invoke
        .mockImplementationOnce(() => new Promise((_, rej) => { rejectFirst = rej; }))
        .mockResolvedValueOnce({ path: `/picked/after-${code}`, grant: `grant-${code}` });
      const pending = nativePathDialog("Open folder", { kind: "folder" });
      await vi.waitFor(() => expect(invoke).toHaveBeenCalledTimes(1));
      // Concurrent pick while first is pending returns null without invoking IPC.
      await expect(nativePathDialog("Concurrent", { kind: "folder" })).resolves.toBeNull();
      expect(invoke).toHaveBeenCalledTimes(1);

      rejectFirst({ code });
      await expect(pending).rejects.toMatchObject({ name: "ClientNoticeError", kind: code });
      await expect(nativePathDialog("Retry", { kind: "folder" })).resolves.toEqual({
        path: `/picked/after-${code}`,
        grant: `grant-${code}`,
      });
    },
  );

  it("preserves unrelated native errors for normal diagnostics and allows a subsequent distinct pick", async () => {
    const error = { code: "unknown_picker_error" };
    invoke
      .mockRejectedValueOnce(error)
      .mockResolvedValueOnce({ path: "/picked/after-unknown", grant: "grant-ok" });
    await expect(nativePathDialog("Open folder", { kind: "folder" })).rejects.toBe(error);
    await expect(nativePathDialog("Retry", { kind: "folder" })).resolves.toEqual({
      path: "/picked/after-unknown",
      grant: "grant-ok",
    });
  });

  it("returns null while another pick is already open", async () => {
    setNativePathDialogBusyForTests(true);
    await expect(
      nativePathDialog("Open project folder", { kind: "folder" }),
    ).resolves.toBeNull();
  });

  it("preserves exact picked folder names including trailing spaces beside a neighbour", async () => {
    invoke.mockResolvedValueOnce({ path: "/tmp/work", grant: null });
    await expect(nativePathDialog("Open project folder", { kind: "folder" }))
      .resolves.toEqual({ path: "/tmp/work", grant: null });

    invoke.mockResolvedValueOnce({ path: "/tmp/work ", grant: null });
    await expect(nativePathDialog("Open project folder", { kind: "folder" }))
      .resolves.toEqual({ path: "/tmp/work ", grant: null });

    invoke.mockResolvedValueOnce({ path: "   ", grant: null });
    await expect(nativePathDialog("Open project folder", { kind: "folder" }))
      .resolves.toBeNull();
  });
});
