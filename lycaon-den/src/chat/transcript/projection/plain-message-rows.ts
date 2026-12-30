import { snapshot } from "solid-js";
import type { Message } from "../../../api/types.ts";
import type { AppStore } from "../../../store/app-state-model.ts";
import { contiguousWindowRows } from "../layout/transcript-window.ts";

/** Array replacements and in-place window patches both invalidate the published rows. */
export function transcriptMessageSnapshot(appStore: AppStore): Message[] {
  const { state } = appStore;
  void state.transcript.revision;
  return snapshot(state.messages);
}

/** Unwrapped rows presented for the active transcript window, including across a live-tail gap. */
export function presentedTranscriptMessages(appStore: AppStore): Message[] {
  const { transcript } = appStore.state;
  void transcript.revision;
  return transcript.hasTailGap
    ? contiguousWindowRows(snapshot(transcript))
    : transcriptMessageSnapshot(appStore);
}
