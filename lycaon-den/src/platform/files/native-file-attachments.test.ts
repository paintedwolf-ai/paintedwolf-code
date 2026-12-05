// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";

const invokeMock = vi.fn();

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invokeMock(...args),
}));

import {
  pickNativeAttachmentFiles,
  shouldUseNativeFileAttachmentPicker,
} from "./native-file-attachments.ts";

describe("native-file-attachments", () => {
  const win = window as unknown as Record<string, unknown>;
  const originalTauri = win.__TAURI_INTERNALS__;
  const originalPlatform = Object.getOwnPropertyDescriptor(Navigator.prototype, "platform");

  afterEach(() => {
    invokeMock.mockReset();
    if (originalTauri === undefined) {
      delete win.__TAURI_INTERNALS__;
    } else {
      win.__TAURI_INTERNALS__ = originalTauri;
    }
    if (originalPlatform) {
      Object.defineProperty(Navigator.prototype, "platform", originalPlatform);
    }
  });

  function setLinuxTauri(enabled: boolean, platform = "Linux x86_64") {
    if (enabled) {
      win.__TAURI_INTERNALS__ = {};
    } else {
      delete win.__TAURI_INTERNALS__;
    }
    Object.defineProperty(Navigator.prototype, "platform", {
      configurable: true,
      get: () => platform,
    });
  }

  it("enables native portal attachment picker only on Linux Tauri", () => {
    setLinuxTauri(false, "Linux x86_64");
    expect(shouldUseNativeFileAttachmentPicker()).toBe(false);

    setLinuxTauri(true, "MacIntel");
    expect(shouldUseNativeFileAttachmentPicker()).toBe(false);

    setLinuxTauri(true, "Linux x86_64");
    expect(shouldUseNativeFileAttachmentPicker()).toBe(true);
  });

  it("redeems multi-file portal grants into exact File objects and returns null on cancel", async () => {
    invokeMock.mockImplementation(async (cmd: string, args: Record<string, unknown>) => {
      if (cmd === "pick_paths") {
        expect(args).toEqual({ options: { title: "Attach files", filter: null } });
        return [
          { path: "/tmp/first.md", grant: "grant-1" },
          { path: "/tmp/second.png", grant: "grant-2" },
        ];
      }
      if (cmd === "read_picked_file") {
        if (args.grant === "grant-1") {
          return { name: "first.md", bytes: Array.from(new TextEncoder().encode("alpha")) };
        }
        if (args.grant === "grant-2") {
          return { name: "second.png", bytes: [137, 80, 78, 71] };
        }
      }
      throw new Error(`unexpected invoke: ${cmd}`);
    });

    const files = await pickNativeAttachmentFiles({
      title: "Attach files",
      multiple: true,
      maxBytes: 1024,
    });
    expect(files).not.toBeNull();
    const [first, second] = files!;
    expect(first).toBeDefined();
    expect(second).toBeDefined();
    expect(files!.map((f) => f.name)).toEqual(["first.md", "second.png"]);
    expect(files!.map((f) => f.type)).toEqual(["text/markdown", "image/png"]);
    expect(await first!.text()).toBe("alpha");
    expect(Array.from(new Uint8Array(await second!.arrayBuffer()))).toEqual([137, 80, 78, 71]);

    // Cancellation returns null without redeeming any grant.
    invokeMock.mockReset();
    invokeMock.mockResolvedValueOnce([]);
    const cancelled = await pickNativeAttachmentFiles({
      title: "Attach files",
      multiple: true,
      maxBytes: 1024,
    });
    expect(cancelled).toBeNull();
    expect(invokeMock).toHaveBeenCalledTimes(1);
  });

  it("refuses picked paths without a read grant", async () => {
    invokeMock.mockResolvedValueOnce([{ path: "/tmp/no-grant.md", grant: null }]);
    await expect(
      pickNativeAttachmentFiles({ title: "Attach files", multiple: true, maxBytes: 1024 }),
    ).rejects.toThrow("read grant");
  });
});
