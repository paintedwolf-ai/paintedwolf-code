import { afterEach, describe, expect, it, vi } from "vitest";
import { supportsNativeFileTabTransfer } from "./item-windows.ts";

describe("supportsNativeFileTabTransfer", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
  });

  it("enables native tab transfer only on Linux", () => {
    expect(supportsNativeFileTabTransfer("linux")).toBe(true);
    expect(supportsNativeFileTabTransfer("macos")).toBe(false);
    expect(supportsNativeFileTabTransfer("windows")).toBe(false);
    expect(supportsNativeFileTabTransfer(null)).toBe(false);
  });

  it("reads the running platform from tauriPlatform when no platform is passed", () => {
    vi.stubEnv("TAURI_ENV_PLATFORM", "linux");
    expect(supportsNativeFileTabTransfer()).toBe(true);

    vi.stubEnv("TAURI_ENV_PLATFORM", "macos");
    expect(supportsNativeFileTabTransfer()).toBe(false);

    vi.stubEnv("TAURI_ENV_PLATFORM", "windows");
    expect(supportsNativeFileTabTransfer()).toBe(false);

    vi.unstubAllEnvs();
    expect(supportsNativeFileTabTransfer()).toBe(false);
  });
});
