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
    "preserves the typed %s condition for the notice rail",
    async (code) => {
      invoke.mockRejectedValueOnce({ code });
      await expect(nativePathDialog("Open folder", { kind: "folder" }))
        .rejects.toMatchObject({ name: "ClientNoticeError", kind: code });
      invoke.mockResolvedValueOnce(null);
      await expect(nativePathDialog("Open folder", { kind: "folder" })).resolves.toBeNull();
    },
  );

  it("preserves unrelated native errors for normal diagnostics", async () => {
    const error = { code: "unknown_picker_error" };
    invoke.mockRejectedValueOnce(error);
    await expect(nativePathDialog("Open folder", { kind: "folder" })).rejects.toBe(error);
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
