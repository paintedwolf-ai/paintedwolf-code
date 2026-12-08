import { createEffect, createSignal, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { createChatContentAccess } from "../transcript/content/chat-content-reader.ts";
import type { CheckInNote } from "../transcript/projection/transcript-item-model.ts";

export type CheckInFacts = { text: string; needsReply: boolean };

/** Reads a check-in's facts from arguments the host retained behind a reference. */
export async function readRetainedCheckIn(
  client: LycaonClient,
  sessionId: string,
  retained: NonNullable<CheckInNote["retainedArgs"]>,
  signal: AbortSignal,
): Promise<CheckInFacts | undefined> {
  const access = createChatContentAccess({ client, sessionId, messageId: retained.messageId, reference: retained.reference });
  const args: unknown = JSON.parse(await access.copyAll(signal));
  if (!args || typeof args !== "object") return undefined;
  const record = args as Record<string, unknown>;
  const text = record[retained.textKey];
  return { text: typeof text === "string" ? text.trim() : "", needsReply: record.needs_reply === true };
}

/**
 * The check-in as drawn: its inline facts, or, when the arguments were compacted,
 * the facts read once through the same reader the tool row's Input pane uses.
 */
export function useCheckInFacts(input: {
  note: Accessor<CheckInNote | undefined>;
  text: Accessor<string>;
  client: Accessor<LycaonClient | null | undefined>;
  sessionId: Accessor<string | null | undefined>;
}): Accessor<CheckInFacts | undefined> {
  const [retained, setRetained] = createSignal<CheckInFacts>();
  createEffect(
    () => {
      const note = input.note(), client = input.client(), sessionId = input.sessionId()?.trim();
      if (!note?.retainedArgs || input.text() || !client || !sessionId) return undefined;
      return { client, sessionId, retainedArgs: note.retainedArgs };
    },
    (source) => {
      setRetained(undefined);
      if (!source) return;
      const abort = new AbortController();
      void readRetainedCheckIn(source.client, source.sessionId, source.retainedArgs, abort.signal)
        .then((facts) => { if (!abort.signal.aborted) setRetained(facts); })
        // An unreadable reference leaves the note as recorded inline.
        .catch(() => undefined);
      return () => abort.abort();
    },
  );
  return () => {
    const note = input.note();
    if (!note) return undefined;
    const loaded = retained();
    return {
      text: input.text() || loaded?.text || "",
      needsReply: note.needsReply || loaded?.needsReply === true,
    };
  };
}
