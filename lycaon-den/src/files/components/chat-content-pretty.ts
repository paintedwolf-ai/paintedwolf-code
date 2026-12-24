import { RuneOffsets } from "../../chat/transcript/content/rune-offsets.ts";
import { Decoration, EditorView } from "@codemirror/view";
import type { Extension } from "@codemirror/state";
import { createEffect, createSignal, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { FormatTool, HostSecretRedactionMeta, RedactedSpan } from "../../api/types.ts";
import type { ChatContentDocument } from "../../chat/transcript/content/chat-content-document.ts";
import {
  formattersForBuffer,
  languageExtensionForBuffer,
  languageLabelForDetectedLanguage,
  languageLabelForPath,
  PLAIN_TEXT_LABEL,
} from "../../components/source/editor/codemirror-lang.ts";
import { declaredLineWidth } from "../../components/source/editor/format-settings.ts";
import { isOutsideRoot } from "../source/outside-namespace.ts";
import {
  redactionMarkModifier,
  redactionMarkTitle,
} from "../../chat/transcript/content/redaction-spans.ts";

interface ChatContentLanguage {
  readonly extension: Extension | null;
  readonly label: string;
  readonly formatters: readonly FormatTool[];
}

export function resolveChatContentLanguage(doc: ChatContentDocument): ChatContentLanguage {
  const path = doc.path?.trim() || "";
  const detected = doc.language?.trim() || "";
  const extension = path || detected ? languageExtensionForBuffer(path, detected || undefined) : null;
  const label = detected
    ? languageLabelForDetectedLanguage(detected, path)
    : path
      ? languageLabelForPath(path)
      : PLAIN_TEXT_LABEL;
  const formatters = path || detected ? formattersForBuffer(path, detected || undefined) : [];
  return { extension, label, formatters };
}

export function useChatContentLineWidth(
  client: Accessor<LycaonClient | null>,
  projectId: Accessor<string>,
  doc: Accessor<ChatContentDocument>,
  formatters: Accessor<readonly FormatTool[]>,
): Accessor<number | undefined> {
  const [lineWidth, setLineWidth] = createSignal<number | undefined>(undefined);
  createEffect(() => {
    const current = doc();
    const pid = projectId().trim();
    const rootId = current.rootId?.trim() || "";
    return {
      apiClient: client(), pid, path: current.path?.trim() || "", rootId,
      outside: isOutsideRoot(pid, rootId),
      sessionId: current.sessionId, tools: formatters(),
    };
  }, ({ apiClient, pid, path, rootId, outside, sessionId, tools }) => {
    setLineWidth(undefined);
    if (!apiClient || !pid || !path || !rootId || outside) {
      return;
    }
    let cancelled = false;
    void apiClient
      .getProjectSourceFormatSettings(pid, path, rootId, sessionId)
      .then((resolved) => {
        if (!cancelled) setLineWidth(declaredLineWidth(resolved.sources, tools));
      })
      .catch(() => undefined);
    return () => { cancelled = true; };
  });
  return lineWidth;
}

/** Full retained text loaded so Pretty can lay it out in one editor. */
export interface ChatRetainedText {
  readonly text: string;
  readonly spans: readonly RedactedSpan[];
}

export function extractInlineRedactionSpans(
  redaction?: HostSecretRedactionMeta,
): RedactedSpan[] {
  if (!redaction?.spans?.length) return [];
  return redaction.spans.filter(
    (span) => span.field === "tool_result.content" || span.field === "content",
  );
}

/** Whether redaction spans, in runes, all lie inside `text`. */
export function redactionSpansFit(text: string, spans: readonly RedactedSpan[]): boolean {
  const runes = RuneOffsets.of(text).runes;
  return spans.every((span) =>
    typeof span.start === "number" && typeof span.length === "number" &&
    span.start >= 0 && span.length >= 0 && span.start + span.length <= runes);
}

export function buildRawRedactionExtension(
  text: string,
  spans: readonly RedactedSpan[],
): Extension {
  if (!spans.length) return [];
  const offsets = RuneOffsets.of(text);
  const marks = spans.flatMap((span) => {
    const from = offsets.toUtf16(span.start);
    const to = offsets.toUtf16(span.start + span.length);
    return to > from
      ? [
          Decoration.mark({
            class: ["den-redaction-mark", redactionMarkModifier(span)]
              .filter(Boolean)
              .join(" "),
            attributes: { "data-tip": redactionMarkTitle(span) },
          }).range(from, to),
        ]
      : [];
  });
  return marks.length ? EditorView.decorations.of(Decoration.set(marks, true)) : [];
}
