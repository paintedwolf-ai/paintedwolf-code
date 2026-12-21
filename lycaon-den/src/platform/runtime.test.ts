// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { defaultEol } from "../components/source/editor/eol.ts";
import { TAURI_PLATFORMS, modPressed, shortcutPlatform } from "../shortcuts/platform.ts";
import {
  detectedPlatform,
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

  it("keeps desktop identity separate from the shortcut layout on an unknown client", () => {
    vi.stubGlobal("window", {});
    vi.stubGlobal("navigator", { userAgent: "", platform: "" });
    for (const platform of TAURI_PLATFORMS) {
      vi.stubEnv("TAURI_ENV_PLATFORM", platform);
      expect(tauriPlatform()).toBe(platform);
      expect(detectedPlatform()).toBe(platform);
      expect(shortcutPlatform()).toBe(platform);
      expect(tauriDragRegionProps()).toEqual({});
    }
    for (const unsupported of ["", "other", ...TAURI_PLATFORMS.map((name) => name + " ")]) {
      vi.stubEnv("TAURI_ENV_PLATFORM", unsupported);
      expect(tauriPlatform()).toBeNull();
      expect(detectedPlatform()).toBeNull();
      expect(usesCustomWindowChrome()).toBe(false);
      expect(defaultEol()).toBe("lf");
      expect(modPressed({ metaKey: true, ctrlKey: false })).toBe(true);
      expect(modPressed({ metaKey: false, ctrlKey: true })).toBe(false);
    }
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

  it("returns explicit unknown instead of guessing from navigator when platform is undeclared", () => {
    vi.stubEnv("TAURI_ENV_PLATFORM", "");
    vi.stubGlobal("window", { __TAURI__: {} });
    for (const nav of [
      { userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X)", platform: "MacIntel" },
      { userAgent: "Mozilla/5.0 (X11; Linux x86_64)", platform: "Linux x86_64" },
      { userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64)", platform: "Win32" },
    ]) {
      vi.stubGlobal("navigator", nav);
      expect(tauriPlatform()).toBeNull();
      expect(detectedPlatform()).toBeNull();
      expect(usesCustomWindowChrome()).toBe(false);
      expect(tauriDragRegionProps()).toEqual({});
      expect(defaultEol()).toBe("lf");
    }
  });

  it("selects editor EOL from the declared platform", () => {
    vi.stubGlobal("navigator", {
      userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X)",
      platform: "MacIntel",
    });
    vi.stubEnv("TAURI_ENV_PLATFORM", "windows");
    expect(detectedPlatform()).toBe("windows");
    expect(defaultEol()).toBe("crlf");

    vi.stubEnv("TAURI_ENV_PLATFORM", "linux");
    expect(detectedPlatform()).toBe("linux");
    expect(defaultEol()).toBe("lf");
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
