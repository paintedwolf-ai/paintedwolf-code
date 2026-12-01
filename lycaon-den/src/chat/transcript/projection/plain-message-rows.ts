import { snapshot } from "solid-js";
import type { Message } from "../../../api/types.ts";
import type { AppStore } from "../../../store/app-state-model.ts";

/** Array replacements and in-place window patches both invalidate the published rows. */
export function transcriptMessageSnapshot(appStore: AppStore): Message[] {
  const { state } = appStore;
  void state.transcript.revision;
  return snapshot(state.messages);
}
