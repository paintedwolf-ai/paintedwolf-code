// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";

const isTauriRuntime = vi.fn(() => false);
const tauriPlatform = vi.fn(() => "linux");
const invoke = vi.fn();

vi.mock("../platform/runtime.ts", () => ({
  isTauriRuntime: () => isTauriRuntime(),
  tauriPlatform: () => tauriPlatform(),
}));

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invoke(...args),
}));

import { createRoot } from "solid-js";
import {
  copyToClipboard,
  createCopyFeedback,
  readClipboardImage,
  readClipboardText,
  writeClipboardText,
} from "./clipboard.ts";
import { createNoticeStore, registerNoticePublisher } from "../notices/notice-store.ts";

describe("clipboard", () => {
  afterEach(() => {
    isTauriRuntime.mockReturnValue(false);
    invoke.mockReset();
    registerNoticePublisher(null);
    vi.unstubAllGlobals();
  });

  it("reads through the host command in the desktop shell", async () => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockResolvedValue("from-os");
    await expect(readClipboardText()).resolves.toEqual({
      readable: true,
      text: "from-os",
    });
    expect(invoke).toHaveBeenCalledWith("read_clipboard_text");
  });

  it("writes through the host command in the desktop shell", async () => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockResolvedValue(undefined);
    await expect(writeClipboardText("/tmp/draft")).resolves.toBeUndefined();
    expect(invoke).toHaveBeenCalledWith("write_clipboard_text", {
      text: "/tmp/draft",
    });
  });

  it("copies exposed editor credentials as the exact text the person selected", async () => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockResolvedValue(undefined);
    const text = "DB_PASSWORD=person-chosen-value";
    const onCopied = vi.fn();
    await expect(copyToClipboard(text, { onCopied })).resolves.toBe(true);
    expect(invoke.mock.calls).toEqual([["write_clipboard_text", { text }]]);
    expect(onCopied).toHaveBeenCalledOnce();
  });

  it("reads navigator.clipboard outside the desktop shell", async () => {
    const readText = vi.fn(async () => "from-web");
    vi.stubGlobal("navigator", { clipboard: { readText } });
    await expect(readClipboardText()).resolves.toEqual({
      readable: true,
      text: "from-web",
    });
    expect(invoke).not.toHaveBeenCalled();
  });

  it("writes navigator.clipboard outside the desktop shell", async () => {
    const writeText = vi.fn(async () => undefined);
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    await expect(writeClipboardText("src/main.ts")).resolves.toBeUndefined();
    expect(writeText).toHaveBeenCalledWith("src/main.ts");
    expect(invoke).not.toHaveBeenCalled();
  });

  it("reports an empty clipboard as readable and empty", async () => {
    const readText = vi.fn(async () => "");
    vi.stubGlobal("navigator", { clipboard: { readText } });
    await expect(readClipboardText()).resolves.toEqual({ readable: true, text: "" });
  });

  it("says it could not read rather than reporting empty", async () => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockRejectedValue(new Error("denied"));
    await expect(readClipboardText()).resolves.toEqual({ readable: false });
  });

  it("publishes one short notice and skips onCopied when the host refuses the write", async () => {
    const store = createNoticeStore();
    registerNoticePublisher(store);
    isTauriRuntime.mockReturnValue(true);
    invoke.mockRejectedValue(new Error("denied"));
    const onCopied = vi.fn();
    await expect(copyToClipboard("src/main.ts", { label: "path", onCopied })).resolves.toBe(false);
    expect(onCopied).not.toHaveBeenCalled();
    const notices = [...store.index().values()].flat();
    expect(notices).toHaveLength(1);
    expect(notices[0]?.title).toBe("Copy failed");
    expect(notices[0]?.message).toBe("Could not copy path to the clipboard.");
  });

  it("reads the clipboard image through the Linux shell only", async () => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockResolvedValue(new Uint8Array([0x89, 0x50, 0x4e, 0x47]).buffer);
    const image = await readClipboardImage();
    expect(invoke).toHaveBeenCalledWith("read_clipboard_image");
    expect([image?.name, image?.type, image?.size]).toEqual(["Pasted image.png", "image/png", 4]);
    expect(Array.from(new Uint8Array(await image!.arrayBuffer()))).toEqual([0x89, 0x50, 0x4e, 0x47]);
    invoke.mockResolvedValue(new Uint8Array([0x01, 0x02, 0x03]).buffer);
    const replaced = await readClipboardImage();
    expect(Array.from(new Uint8Array(await replaced!.arrayBuffer()))).toEqual([0x01, 0x02, 0x03]);
    invoke.mockResolvedValue(new ArrayBuffer(0));
    expect(await readClipboardImage()).toBeNull();
    tauriPlatform.mockReturnValue("macos");
    invoke.mockClear();
    expect(await readClipboardImage()).toBeNull();
    expect(invoke).not.toHaveBeenCalled();
    tauriPlatform.mockReturnValue("linux");
  });

  it("explains why the clipboard image could not be read", async () => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockRejectedValueOnce({ code: "image_too_large" });
    await expect(readClipboardImage()).rejects.toThrow("The clipboard image is too large to paste.");
    invoke.mockRejectedValueOnce({ code: "timeout" });
    await expect(readClipboardImage()).rejects.toThrow("The clipboard image could not be read.");
  });

  it("binds createCopyFeedback to the newest press so a late success cannot light the tick after a newer failure", async () => {
    let resolveFirst: (() => void) | undefined;
    let rejectSecond: ((err: Error) => void) | undefined;
    let calls = 0;
    const writeText = vi.fn(() => {
      calls += 1;
      if (calls === 1) return new Promise<void>((r) => { resolveFirst = r; });
      return new Promise<void>((_r, rej) => { rejectSecond = rej; });
    });
    vi.stubGlobal("navigator", { clipboard: { writeText } });

    let dispose!: () => void;
    const feedback = createRoot((d) => {
      dispose = d;
      return createCopyFeedback(1000);
    });
    try {
      const first = feedback.copy("first", { label: "path" });
      const second = feedback.copy("second", { label: "path" });

      await vi.waitFor(() => expect(writeText).toHaveBeenCalledTimes(2));
      rejectSecond!(new Error("denied"));
      await expect(second).resolves.toBe(false);
      expect(feedback.copied()).toBe(false);

      resolveFirst!();
      await expect(first).resolves.toBe(true);
      expect(feedback.copied()).toBe(false);
    } finally {
      dispose();
    }
  });
});
