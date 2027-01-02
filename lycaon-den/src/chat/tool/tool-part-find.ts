import type { LycaonClient } from "../../api/client.ts";
import type { ToolPartView } from "./tool-part-model.ts";
import { isApiErrorCode } from "../../api/http.ts";
import { findLiteralOffsets } from "../../find/find-match.ts";
import type { VirtualListMatch } from "../../find/virtual-list-find.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";

export const TOOL_CONTENT_REVEAL_EVENT = "den:tool-content-reveal";

/** Text Find searches for a collapsed card, from its data; retained content searches remotely. */
export function toolPartFindCorpus(part: ToolPartView): string {
  if (part.foldMembers?.length) return [{ ...part, foldMembers: undefined }, ...part.foldMembers].map(toolPartFindCorpus).join("\n");
  if (part.commandActivity) return [part.commandActivity.fact.label, part.commandActivity.fact.subject, part.commandActivity.fact.outcome, ...part.commandActivity.calls.map(toolPartFindCorpus)].join("\n");
  return [part.title, part.displaySubject, part.argsReference ? "" : JSON.stringify(part.args), part.outputReference ? "" : part.output]
    .filter(Boolean)
    .join("\n");
}

export type ToolPartSearchResult = {
  matches: VirtualListMatch[];
  incomplete: boolean;
};

/** Search card data without creating its body or downloading retained output. */
export async function searchToolPart(
  part: ToolPartView,
  sessionId: string | undefined,
  query: string,
  sensitive: boolean,
  signal: AbortSignal,
  options?: { referencesOnly?: boolean; client?: LycaonClient | null },
): Promise<ToolPartSearchResult> {
  const referencesOnly = options?.referencesOnly === true;
  const matches: VirtualListMatch[] = [];
  let incomplete = false;
  if (part.foldMembers?.length) {
    for (const member of [{ ...part, foldMembers: undefined }, ...part.foldMembers]) {
      if (signal.aborted || matches.length >= 10000) break;
      const found = await searchToolPart(member, sessionId, query, sensitive, signal, options);
      if (found.incomplete) incomplete = true;
      matches.push(...found.matches.map(match => ({ ...match, toolCallId: match.toolCallId ?? member.toolCallId })));
    }
    return { matches: matches.slice(0, 10000), incomplete };
  }
  if (part.commandActivity) {
    if (!referencesOnly) {
      const fact = part.commandActivity.fact;
      const header = [fact.label, fact.subject, fact.outcome].join(" · ");
      matches.push(...findLiteralOffsets(header, query, sensitive, 10000).map(match => ({ from: match.start, to: match.start + match.length, field: "title", toolCallId: part.toolCallId })));
    }
    for (const call of part.commandActivity.calls) {
      if (signal.aborted || matches.length >= 10000) break;
      const found = await searchToolPart(call, sessionId, query, sensitive, signal, options);
      if (found.incomplete) incomplete = true;
      matches.push(...found.matches.map(match => ({ ...match, toolCallId: call.toolCallId })));
    }
    return { matches: matches.slice(0, 10000), incomplete };
  }
  for (const [field, text, reference, messageId] of [
    ["title", part.title ?? "", undefined, part.messageId],
    ["tool_args", JSON.stringify(part.args ?? {}), part.argsReference, part.argsMessageId ?? part.assistantMessageId],
    ["tool_output", part.output ?? "", part.outputReference, part.messageId],
  ] as const) {
    if (matches.length >= 10000 || signal.aborted) break;
    const client = reference ? (options?.client ?? getLycaonClient()) : undefined;
    if (!reference || !client || !sessionId) {
      if (!referencesOnly) {
        matches.push(...findLiteralOffsets(text, query, sensitive, 10000-matches.length).map(match => ({ from: match.start, to: match.start+match.length, field })));
      }
      continue;
    }
    const collect = async () => {
      const found: typeof matches = [];
      for (let cursor: string | undefined = undefined; matches.length + found.length < 10000; ) {
        const page = await client.searchChatContent(sessionId, messageId, reference, query, cursor, sensitive, signal);
        if (signal.aborted) return [];
        found.push(...page.matches.map(match => ({ from: match.offset, to: match.offset+match.length, field })));
        if (!page.next_cursor) break;
        cursor = page.next_cursor;
      }
      return found;
    };
    // An engine restart expires cursors; the field is searched again once.
    try {
      matches.push(...await collect().catch(cause => {
        if (isApiErrorCode(cause, ["cursor_generation_expired"])) return collect();
        throw cause;
      }));
    } catch {
      if (signal.aborted) return { matches: [], incomplete: false };
      incomplete = true;
      continue;
    }
    if (signal.aborted) return { matches: [], incomplete: false };
  }
  return { matches: matches.slice(0, 10000), incomplete };
}
