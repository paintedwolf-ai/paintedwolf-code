import {
  displayBinding,
  parseChord,
} from "../src/shortcuts/chord.ts";
import { DEFAULT_NAV_LEADER_CHORDS } from "../src/shortcuts/keymap.ts";
import type { TauriPlatform } from "../src/platform/runtime.ts";

export type E2eShortcutPlatform = TauriPlatform | NodeJS.Platform;

export type E2eChordSpec = {
  canonical: string;
  press: string;
  display: string;
};

/**
 * Maps a Node or Tauri platform name to the shared keymap platform.
 * Local Playwright browsers run on the runner OS, so `process.platform` matches
 * the browser's `detectedPlatform()` unless a caller passes an explicit override.
 */
export function e2eShortcutPlatform(
  platform: E2eShortcutPlatform = process.platform,
): TauriPlatform {
  if (platform === "macos" || platform === "darwin") return "macos";
  if (platform === "windows" || platform === "win32") return "windows";
  if (platform === "linux") return "linux";
  throw new Error(`Unsupported E2E shortcut platform: ${platform}`);
}

/** Converts a canonical chord (e.g. "Mod+K", "Mod+Shift+;") into a Playwright press string. */
export function playwrightPressForChord(
  canonical: string,
  platform: E2eShortcutPlatform = process.platform,
): string {
  const resolvedPlatform = e2eShortcutPlatform(platform);
  const parts = parseChord(canonical);
  if (!parts) {
    throw new Error(`Invalid canonical chord for Playwright press: ${canonical}`);
  }
  const tokens: string[] = [];
  if (parts.mod) tokens.push(resolvedPlatform === "macos" ? "Meta" : "Control");
  if (parts.ctrl) tokens.push("Control");
  if (parts.alt) tokens.push("Alt");
  if (parts.shift) tokens.push("Shift");
  if (parts.super) tokens.push("Meta");
  const key = /^[A-Z]$/.test(parts.key) ? parts.key.toLowerCase() : parts.key;
  tokens.push(key);
  return tokens.join("+");
}

/** Derives both the Playwright press string and exact display label for a canonical chord. */
export function e2eChord(
  canonical: string,
  platform: E2eShortcutPlatform = process.platform,
): E2eChordSpec {
  const resolvedPlatform = e2eShortcutPlatform(platform);
  return {
    canonical,
    press: playwrightPressForChord(canonical, resolvedPlatform),
    display: displayBinding(canonical, resolvedPlatform),
  };
}

/** Derives the stock navigation leader press and display strings from the shared keymap. */
export function e2eNavLeader(
  platform: E2eShortcutPlatform = process.platform,
): E2eChordSpec {
  const resolvedPlatform = e2eShortcutPlatform(platform);
  return e2eChord(DEFAULT_NAV_LEADER_CHORDS[resolvedPlatform], resolvedPlatform);
}
