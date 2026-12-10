import type { DisplayTranscriptItem } from "../../chat/transcript/projection/transcript-item-model.ts";
import { useTranscriptEntry } from "../../chat/transcript/presentation/transcript-entry.ts";

type HostNoticeItem = Extract<DisplayTranscriptItem, { kind: "host_notice" }>;

export function hostNoticeItem(item: DisplayTranscriptItem): HostNoticeItem | null {
  return item.kind === "host_notice" ? item : null;
}

/** A host notice for the person, drawn from its catalog message. */
export function HostNoticeRow(props: { item: HostNoticeItem; sessionId?: string | null }) {
  const { bindTranscriptEntry } = useTranscriptEntry(() => ({
    sessionId: props.sessionId ?? undefined,
    entryKey: props.item.key,
  }));
  return (
    <p
      ref={bindTranscriptEntry}
      class="den-host-notice"
      role="note"
      data-testid="host-notice"
      data-message-id={props.item.key}
      data-code={props.item.code}
    >
      {props.item.text}
    </p>
  );
}
