import { workerTranscriptMarkdownSource } from "../markdown/markdown-output.ts";
import type { DisplayTranscriptItem } from "../transcript/projection/transcript-item-model.ts";
import type { VirtualListMatch } from "../../find/virtual-list-find.ts";
import { findLiteralOffsets } from "../../find/find-match.ts";
import { searchToolPart, type ToolPartSearchResult } from "../tool/tool-part-find.ts";

/** Comparison readers keep their existing search and reveal contract. */
export function workerItemHasExternalFind(item: DisplayTranscriptItem): boolean {
  return item.kind === "worker_file_edit";
}

export async function searchWorkerItem(item: DisplayTranscriptItem, sessionId: string | undefined, query: string, sensitive: boolean, signal: AbortSignal): Promise<ToolPartSearchResult> {
  if (workerItemHasExternalFind(item)) return { matches: [], incomplete: false };
  const parts = item.kind === "tool" ? [item.part] :
    item.kind === "activity_group" ? item.entries.flatMap(entry => entry.kind === "tool" ? [entry.part] : []) : [];
  if (parts.length) {
    const found: VirtualListMatch[] = [];
    let incomplete = false;
    for (const part of parts) {
      if (signal.aborted || found.length >= 10000) break;
      const result = await searchToolPart(part, sessionId, query, sensitive, signal);
      if (result.incomplete) incomplete = true;
      found.push(...result.matches.map(match => ({ ...match, toolCallId: match.toolCallId ?? part.toolCallId })));
    }
    return { matches: found.slice(0, 10000), incomplete };
  }
  return {
    matches: findLiteralOffsets(workerItemSearchText(item), query, sensitive).map(match => ({ from: match.start, to: match.start + match.length })),
    incomplete: false,
  };
}

/** The text each row kind shows, so find matches what the reader sees. */
function workerItemSearchText(item: DisplayTranscriptItem): string {
  switch (item.kind) {
    case "user":
    case "pending_user":
    case "assistant":
    case "draft":
    case "fallback":
      return workerTranscriptMarkdownSource(item.text);
    case "blueprint_card":
      return item.content;
    case "host_notice":
      return item.text;
    case "workflow_boundary":
      return item.label;
    case "progress_complete":
    case "progress_update":
      return item.steps.map(step=>step.label).join("\n");
    case "checkpoint":
      return [item.meta.subject,item.meta.causing_command].filter(Boolean).join("\n");
    case "workflow_feedback":
    case "workflow_explain":
    case "tool":
    case "activity_group":
    case "worker_file_edit":
    case "time_marker":
    case "unread_marker":
    case "turn_tail":
      return "";
  }
}
