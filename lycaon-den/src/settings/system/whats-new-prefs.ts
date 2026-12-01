import { createSignal } from "solid-js";
import type { DenWhatsNewPrefs } from "../../../shared/app-state-types.ts";
import {
  getAppStateSnapshot,
} from "../../store/app-state-snapshot.ts";
import { persistAppStateInBackground } from "../../store/app-state-background-write.ts";

let lastSeenVersion: string | undefined;
let prefsReady = false;
const [prefsVersion, bumpPrefsVersion] = createSignal(0);

function updatePrefs(version: string | undefined, ready: boolean): void {
  if (lastSeenVersion === version && prefsReady === ready) return;
  lastSeenVersion = version;
  prefsReady = ready;
  bumpPrefsVersion(value => value + 1);
}

/** Durable What's New latch — version whose notes were acknowledged or seeded. */
export function whatsNewLastSeenVersion(): string | undefined {
  prefsVersion();
  return lastSeenVersion;
}

/** True after snapshot sync has applied. */
export function whatsNewPrefsReady(): boolean {
  prefsVersion();
  return prefsReady;
}

export function resolveLastSeenVersion(
  prefs?: DenWhatsNewPrefs,
): string | undefined {
  const v = prefs?.lastSeenVersion;
  return typeof v === "string" && v.trim() ? v.trim() : undefined;
}

export function syncWhatsNewFromSnapshot(): void {
  updatePrefs(resolveLastSeenVersion(getAppStateSnapshot().whatsNew), true);
}

export async function saveLastSeenVersion(version: string): Promise<void> {
  const trimmed = version.trim();
  updatePrefs(trimmed || undefined, true);
  await persistAppStateInBackground({
    whatsNew: {
      ...getAppStateSnapshot().whatsNew,
      ...(trimmed ? { lastSeenVersion: trimmed } : {}),
    },
  });
}

/** Test hook — reset latch between cases. */
export function resetWhatsNewPrefsForTests(
  prefs?: DenWhatsNewPrefs,
  ready = true,
): void {
  updatePrefs(resolveLastSeenVersion(prefs), ready);
}
