/** Device font selections propagate through shared CSS properties. */
import { createSignal } from "solid-js";
import type { DenAppearancePrefs } from "../../../shared/app-state-types.ts";
import { getAppStateSnapshot } from "../../store/app-state-snapshot.ts";
import {
  applyFontSelections,
  warmFontSelections,
} from "../../fonts/font-application.ts";
import { rememberBootFonts } from "../../fonts/boot-font-cache.ts";
import { resolveFontSelection } from "../../fonts/font-catalog.ts";
import type { DenFontRole } from "../../fonts/font-catalog.generated.ts";
import { patchAppearancePrefs } from "./appearance-state.ts";

let currentFonts = resolveFontPrefs();
const [fontVersion, bumpFontVersion] = createSignal(0);

export function fontSelection(role: DenFontRole): string {
  fontVersion();
  return currentFonts[role];
}

function updateFontSelections(next: Record<DenFontRole, string>): void {
  if (next.ui === currentFonts.ui && next.mono === currentFonts.mono) return;
  currentFonts = next;
  bumpFontVersion(value => value + 1);
}

export function resolveFontPrefs(
  prefs?: DenAppearancePrefs,
): Record<DenFontRole, string> {
  return {
    ui: resolveFontSelection("ui", prefs?.uiFont),
    mono: resolveFontSelection("mono", prefs?.monoFont),
  };
}

export function syncFontPrefsFromSnapshot(): void {
  const resolved = resolveFontPrefs(getAppStateSnapshot().appearance);
  updateFontSelections(resolved);
  applyFonts(resolved);
}

/** Applies fonts and records the resulting boot paint. */
function applyFonts(next: Record<DenFontRole, string>): void {
  applyFontSelections(next);
  warmFontSelections(next);
  rememberBootFonts(next);
}

async function persist(next: Record<DenFontRole, string>): Promise<void> {
  updateFontSelections(next);
  applyFonts(next);
  await patchAppearancePrefs({
    uiFont: next.ui,
    monoFont: next.mono,
  });
}

export async function setFontSelection(
  role: DenFontRole,
  selection: string,
): Promise<void> {
  await persist({ ...currentFonts, [role]: selection });
}

/** Test-only preference reset. */
export function resetFontPrefsForTests(prefs?: DenAppearancePrefs): void {
  updateFontSelections(resolveFontPrefs(prefs));
}
