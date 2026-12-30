import type { Message } from "../../../api/types.ts";
import { PROGRAM_ACTIVITY_TOOLS, toolDrawsWhileRunning } from "../../tool/tool-transcript-visibility.ts";
import type { ToolPartView } from "../../tool/tool-part-model.ts";
import type { RawTranscriptItem, TranscriptBuildOptions, TranscriptItem } from "./transcript-item-model.ts";
import { MESSAGE_KIND } from "../../../api/vocab.generated.ts";

/**
 * Where rows sit. A row keeps the place it is first drawn at: the ordinal of the message that
 * first shows it, then its tier within that ordinal.
 */
export type TranscriptOrder = {
  ordById: ReadonlyMap<string, number>;
  /** Notes read above the calls of the assistant row they follow. */
  noteIds: ReadonlySet<string>;
  /** Whether a tool's row is drawn before its result arrives. */
  drawsWhileRunning: (tool: string) => boolean;
};

export const UNORDERED = Number.MAX_SAFE_INTEGER;

/** A message without a durable ordinal sorts last. */
export function messageOrd(message: Message): number {
  return message.ord ?? UNORDERED;
}

export function buildTranscriptOrder(
  messages: readonly Message[],
  opts: TranscriptBuildOptions = {},
  position: (message: Message) => number = messageOrd,
): TranscriptOrder {
  const ordById = new Map<string, number>();
  const noteIds = new Set<string>();
  const byId = new Map<string, Message>();
  for (const msg of messages) {
    ordById.set(msg.id, position(msg));
    byId.set(msg.id, msg);
  }
  // A note sits with the carrier the host named; one without a stored carrier keeps its own place.
  for (const msg of messages) {
    const carrier = msg.kind === MESSAGE_KIND.AGENT_NOTE && msg.note_carrier_id ? byId.get(msg.note_carrier_id) : undefined;
    if (carrier?.tool_calls?.length) {
      ordById.set(msg.id, position(carrier));
      noteIds.add(msg.id);
    }
  }
  const view = { verboseMode: opts.verboseMode ?? false };
  return { ordById, noteIds, drawsWhileRunning: (tool) => toolDrawsWhileRunning(tool, view) };
}

/** Order within one ordinal. */
export const TIER = {
  /** The message's own row. */
  row: 0,
  note: 1,
  /** Decision rows precede the calls they decided for. */
  decision: 2,
  /** Calls in batch order, each followed by its approval. */
  call: 3,
  diff: 4,
} as const;

export type TranscriptOrdSortKey = {
  ord: number;
  tier: number;
  /** Position within the tier. */
  index: number;
};

/** A call's row sits at its assistant row when drawn while running, otherwise at its result. */
export function callOrd(part: ToolPartView, order: TranscriptOrder): number {
  const id = part.shownInFlight || order.drawsWhileRunning(part.tool) ? part.assistantMessageId : part.messageId;
  return order.ordById.get(id) ?? UNORDERED;
}

export function transcriptItemOrdKey(item: RawTranscriptItem, order: TranscriptOrder): TranscriptOrdSortKey {
  const at = (id: string, tier: number, index = 0): TranscriptOrdSortKey => ({
    ord: order.ordById.get(id) ?? UNORDERED,
    tier,
    index,
  });
  switch (item.kind) {
    case "user":
    case "assistant":
    case "draft":
    case "progress_complete":
    case "progress_update":
    case "workflow_feedback":
    case "workflow_explain":
    case "workflow_boundary":
    case "index_warming":
    case "blueprint_card":
    case "host_notice":
    case "fallback":
      return at(item.key, order.noteIds.has(item.key) ? TIER.note : TIER.row);
    case "tool":
      return { ord: callOrd(item.part, order), tier: TIER.call, index: 2 * (item.batchOrder ?? 0) };
    case "checkpoint": {
      const call = item.call;
      if (!call) return at(item.parentMessageId, TIER.call, 1);
      // A command approval may appear before the program has activity.
      const atResult = call.resultMessageId !== undefined &&
        !PROGRAM_ACTIVITY_TOOLS.has(call.tool.toLowerCase()) && !order.drawsWhileRunning(call.tool);
      return at(atResult ? call.resultMessageId! : item.parentMessageId, TIER.call, 2 * call.index + 1);
    }
    case "turn_load":
      return at(item.row.anchorMessageId, TIER.decision);
    case "worker_file_edit":
      return at(item.anchorMessageId, TIER.diff);
    default: {
      const _exhaustive: never = item;
      return _exhaustive;
    }
  }
}

/** Every message that places a row. */
export function transcriptRowMessageIds(item: TranscriptItem): string[] {
  switch (item.kind) {
    case "tool":
      return [item.part.messageId];
    case "checkpoint":
      return [item.parentMessageId];
    case "activity_group": {
      const ids = new Set<string>();
      if (item.anchorMessageId) ids.add(item.anchorMessageId);
      for (const entry of item.entries) {
        if (entry.kind === "tool") {
          ids.add(entry.part.messageId);
          ids.add(entry.part.assistantMessageId);
        } else if (entry.kind === "index_warming") {
          ids.add(entry.key);
        }
      }
      for (const approval of item.approvals) {
        ids.add(approval.parentMessageId);
        if (approval.call?.resultMessageId) ids.add(approval.call.resultMessageId);
      }
      for (const fold of item.folds) {
        for (const step of fold.steps) {
          if (step.messageId) ids.add(step.messageId);
        }
      }
      return [...ids];
    }
    case "turn_load":
      return [item.row.anchorMessageId];
    case "worker_file_edit":
    case "time_marker":
    case "unread_marker":
    case "turn_tail":
      return [item.anchorMessageId];
    default:
      return [item.key];
  }
}

/** The first message ordinal a presented row holds; undefined while it has no durable ordinal. */
export function transcriptItemOrd(
  item: TranscriptItem,
  ordById: ReadonlyMap<string, number>,
): number | undefined {
  let first: number | undefined;
  for (const id of transcriptRowMessageIds(item)) {
    const ord = ordById.get(id);
    if (ord !== undefined && ord > 0 && ord !== UNORDERED && (first === undefined || ord < first)) first = ord;
  }
  return first;
}

/** A row's place, for rendered transcript order checks. */
export function transcriptItemOrdSortKey(
  item: RawTranscriptItem,
  messages: readonly Message[],
  opts?: TranscriptBuildOptions,
): TranscriptOrdSortKey {
  return transcriptItemOrdKey(item, buildTranscriptOrder(messages, opts));
}

export function compareTranscriptOrdSortKeys(
  a: TranscriptOrdSortKey,
  b: TranscriptOrdSortKey,
): number {
  return a.ord - b.ord || a.tier - b.tier || a.index - b.index;
}

export function sortTranscriptItemsByOrd<T extends RawTranscriptItem>(
  items: readonly T[],
  messages: readonly Message[],
  opts?: TranscriptBuildOptions,
): T[] {
  return sortItemsInOrder(items, buildTranscriptOrder(messages, opts));
}

/**
 * A row whose message is outside the order shares its neighbor's key, so the stable sort keeps
 * it where the span placed it instead of sending it to the tail.
 */
function holdUnorderedRowsInPlace(
  rows: { key: TranscriptOrdSortKey; keepLast: boolean }[],
): void {
  let previous: TranscriptOrdSortKey | undefined;
  for (const row of rows) {
    if (row.key.ord !== UNORDERED) previous = row.key;
    else if (!row.keepLast && previous) row.key = previous;
  }
  const leading = rows.find((row) => row.key.ord !== UNORDERED)?.key;
  if (!leading) return;
  for (const row of rows) {
    if (row.key.ord !== UNORDERED) break;
    if (!row.keepLast) row.key = leading;
  }
}

export function sortItemsInOrder<T extends RawTranscriptItem>(items: readonly T[], order: TranscriptOrder): T[] {
  const indexed = items.map((item) => ({
    item,
    key: transcriptItemOrdKey(item, order),
    // Known messages without a durable ordinal sort last rather than riding an earlier row's tier.
    keepLast: order.ordById.get(item.key) === UNORDERED,
  }));
  holdUnorderedRowsInPlace(indexed);
  indexed.sort((a, b) => compareTranscriptOrdSortKeys(a.key, b.key));
  return indexed.map((row) => row.item);
}
