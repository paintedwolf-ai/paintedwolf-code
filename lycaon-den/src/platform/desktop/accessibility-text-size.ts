/** Applies the host accessibility text scale to `--den-text-scale`. */

import { createSignal } from "solid-js";
import { isTauriRuntime } from "../runtime.ts";
import { listenHostEvent } from "../windows/window-channel.ts";
import { refreshLayoutBands } from "../../layout/layout-bands.ts";

export const TEXT_SIZE_CHANGED_EVENT = "accessibility://text-size-changed";

export type TextSizePayload = {
  category: string;
  textScale: number;
  /** Monotonic versions reject snapshots older than the latest live update. */
  revision: number;
};

/** Largest scale the host reports: the AX5 body size over the 17pt default. */
export const MAX_TEXT_SCALE = 53 / 17;

/** Reported while a Linux desktop exposes a text scaling factor the web view applies itself. */
export const LINUX_TEXT_SCALING_CATEGORY = "linux-text-scaling-factor";

let operatingSystemTextScale = 1;
let productTextScale = 1;
let currentTextScale = 1;
let currentTextSizeCategory = "default";
const [scale, publishScale] = createSignal(currentTextScale);
const [category, publishCategory] = createSignal(currentTextSizeCategory);

export function effectiveTextScale(): number {
  scale();
  return currentTextScale;
}

export function hostTextSizeCategory(): string {
  category();
  return currentTextSizeCategory;
}

function setHostTextSizeCategory(next: string): void {
  currentTextSizeCategory = next;
  publishCategory(next);
}

/** Apply the composed operating-system and product reading scale. */
function applyEffectiveTextScale(): void {
  if (typeof document === "undefined") return;
  currentTextScale = operatingSystemTextScale * productTextScale;
  document.documentElement.style.setProperty("--den-text-scale", String(currentTextScale));
  publishScale(currentTextScale);
  // Layout bands resolve rem thresholds against the updated root font size.
  refreshLayoutBands();
}

/** Set the operating-system accessibility scale on `:root` / `documentElement`. */
export function applyTextScale(textScale: number): void {
  operatingSystemTextScale = textScale;
  applyEffectiveTextScale();
}

/** Set the device's product reading-scale multiplier. */
export function applyProductTextScale(textScale: number): void {
  productTextScale = textScale;
  applyEffectiveTextScale();
}

/** Test-only reset for the two composed scale inputs. */
export function resetTextScaleForTests(): void {
  operatingSystemTextScale = 1;
  productTextScale = 1;
  latestTextSizeRevision = -1;
  setHostTextSizeCategory("default");
  applyEffectiveTextScale();
}

export function applyTextSizePayload(payload: TextSizePayload): void {
  if (payload.revision < latestTextSizeRevision) return;
  latestTextSizeRevision = payload.revision;
  setHostTextSizeCategory(payload.category);
  applyTextScale(payload.textScale);
}

let latestTextSizeRevision = -1;

/** Apply the current host scale and subscribe to updates. */
export async function setupAccessibilityTextSize(): Promise<void> {
  if (!isTauriRuntime()) return;
  try {
    const { invoke } = await import("@tauri-apps/api/core");
    await listenHostEvent<TextSizePayload>(TEXT_SIZE_CHANGED_EVENT, (event) => {
      applyTextSizePayload(event.payload);
    });
    const initial = await invoke<TextSizePayload>("accessibility_preferred_text_size");
    applyTextSizePayload(initial);
  } catch {
    /* Keep the CSS default when host lookup fails. */
  }
}
