import { snapshot } from "solid-js";
import type { Message } from "../../../api/types.ts";
import type { AppStore } from "../../../store/app-state-model.ts";

/**
 * The store's transcript rows as a plain array.
 *
 * The store replaces a row whole, so reading each slot is the only subscription a consumer
 * needs; projection and indexes then read plain rows instead of paying a proxy trap per field.
 * Each call returns a fresh array and preserves the plain identity of whole rows.
 */
export function plainMessageRows(rows: readonly Message[]): Message[] {
  const raw = snapshot(rows);
  const out: Message[] = new Array(rows.length);
  for (let index = 0; index < out.length; index++) {
    void rows[index];
    out[index] = raw[index]!;
  }
  return out;
}


/** Array replacements and in-place window patches both invalidate the published rows. */
export function transcriptMessageSnapshot(appStore: AppStore): Message[] {
  const { state } = appStore;
  void state.transcript.revision;
  return snapshot(state.messages);
}
