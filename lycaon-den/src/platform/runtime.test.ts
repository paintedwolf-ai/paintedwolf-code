// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  isTauriRuntime,
  tauriDragRegionProps,
  tauriPlatform,
  usesCustomWindowChrome,
  waitForTauriRuntime,
} from "./runtime.ts";

describe("tauri platform chrome", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
  });

  it("uses custom chrome drag regions on macOS and Linux", () => {
    for (const platform of ["macos", "linux"] as const) {
      vi.stubEnv("TAURI_ENV_PLATFORM", platform);
      vi.stubGlobal("window", { __TAURI_INTERNALS__: {} });
      expect(usesCustomWindowChrome()).toBe(true);
      expect(tauriDragRegionProps()).toEqual({ "data-tauri-drag-region": "" });
      expect(tauriDragRegionProps({ deep: true })).toEqual({
        "data-tauri-drag-region": "deep",
      });
    }
  });

  it("falls back to navigator when build-time platform is missing in Tauri", () => {
    vi.stubGlobal("window", { __TAURI__: {} });
    vi.stubGlobal("navigator", {
      userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X)",
      platform: "MacIntel",
    });
    expect(tauriPlatform()).toBe("macos");
    expect(usesCustomWindowChrome()).toBe(true);
  });

  it("does not treat the build target alone as the desktop runtime", () => {
    vi.stubEnv("TAURI_ENV_PLATFORM", "macos");
    vi.stubGlobal("window", {});
    expect(isTauriRuntime()).toBe(false);
    expect(tauriDragRegionProps()).toEqual({});
  });

  it("uses native title bar on Windows and web", () => {
    vi.stubEnv("TAURI_ENV_PLATFORM", "windows");
    expect(usesCustomWindowChrome()).toBe(false);
    expect(tauriDragRegionProps()).toEqual({});
  });
});

describe("waitForTauriRuntime", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("returns true immediately when Tauri globals are present", async () => {
    vi.stubGlobal("window", { __TAURI__: {} });
    await expect(waitForTauriRuntime(100)).resolves.toBe(true);
  });

  it("waits until Tauri globals appear", async () => {
    vi.useFakeTimers();
    const win: Record<string, unknown> = {};
    vi.stubGlobal("window", win);
    const pending = waitForTauriRuntime(500);
    win.__TAURI__ = {};
    await vi.advanceTimersByTimeAsync(60);
    await expect(pending).resolves.toBe(true);
  });
});
