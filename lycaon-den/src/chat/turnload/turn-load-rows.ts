import type { Message, TurnLoad, TurnLoadBoundary, TurnLoadTool } from "../../api/types.ts";
import { isDraftStatusDiscarded } from "../../api/vocab-groups.generated.ts";
import { formatDuration } from "../../time/time-copy.ts";
import { isInternalTranscriptUserMessage } from "../transcript/projection/message-transcript.ts";
import {
  MESSAGE_ORIGIN,
  MESSAGE_ROLE,
  TURN_LOAD_CACHE_STATE,
  TURN_LOAD_COLD_REASON,
  TURN_LOAD_TOOL_SOURCE,
  TURN_LOAD_TRIGGER,
} from "../../api/vocab.generated.ts";

/** A turn decision drawn in the tool activity span it established. */
export type TurnLoadRow = {
  key: string;
  role: "tools";
  load: TurnLoad;
  /** Assistant message whose activity span the row joins. */
  assistantMessageId: string;
  /** Message where the row is ordered. */
  anchorMessageId: string;
  workflowRunId?: string;
};

const rowKey = (load: TurnLoad, role: TurnLoadRow["role"]): string =>
  `turn-load:${load.opening_message_id}:${load.trigger}:${load.tool_call_id ?? ""}:${role}`;

function orderMessages(messages: readonly Message[]): Message[] {
  return [...messages].sort(
    (a, b) =>
      (a.ord ?? Number.MAX_SAFE_INTEGER) - (b.ord ?? Number.MAX_SAFE_INTEGER) ||
      a.id.localeCompare(b.id),
  );
}

/** A person's prompt opens a turn the way the host's turn ledger keys it. */
export function messageOpensLoadTurn(message: Message): boolean {
  return message.role === MESSAGE_ROLE.USER && message.origin === MESSAGE_ORIGIN.USER && !isInternalTranscriptUserMessage(message);
}

function hasLiveToolCalls(message: Message): boolean {
  return message.role === MESSAGE_ROLE.ASSISTANT && (message.tool_calls?.length ?? 0) > 0 && !isDraftStatusDiscarded(message.draft_status);
}

/** Where each turn's first tool activity and each model call live. */
type TurnAnchors = {
  firstToolAssistantByOpening: Map<string, Message>;
};

function indexTurnAnchors(messages: readonly Message[]): TurnAnchors {
  const firstToolAssistantByOpening = new Map<string, Message>();
  let opening: string | undefined;
  for (const message of orderMessages(messages)) {
    if (messageOpensLoadTurn(message)) {
      opening = message.id;
      continue;
    }
    if (message.role !== MESSAGE_ROLE.ASSISTANT) continue;
    if (opening && hasLiveToolCalls(message) && !firstToolAssistantByOpening.has(opening)) {
      firstToolAssistantByOpening.set(opening, message);
    }
  }
  return { firstToolAssistantByOpening };
}

/** Rows for every decided receipt whose turn reached a tool call. */
export function turnLoadRows(
  messages: readonly Message[],
  turnLoads: Readonly<Record<string, readonly TurnLoad[]>> | undefined,
): TurnLoadRow[] {
  if (!turnLoads) return [];
  const rows: TurnLoadRow[] = [];
  let anchors: TurnAnchors | undefined;
  const anchorIndex = () => (anchors ??= indexTurnAnchors(messages));
  for (const loads of Object.values(turnLoads)) {
    for (const load of loads) {
      if (load.abstained) continue;
      if (load.trigger === TURN_LOAD_TRIGGER.TURN) {
        const anchor = anchorIndex().firstToolAssistantByOpening.get(load.opening_message_id);
        if (!anchor) continue;
        const base = {
          load,
          assistantMessageId: anchor.id,
          anchorMessageId: anchor.id,
          workflowRunId: anchor.workflow_run_id?.trim() || undefined,
        };
        rows.push({ ...base, key: rowKey(load, "tools"), role: "tools" });
        continue;
      }
    }
  }
  return rows;
}

/** What the transcript calls the engine; its structured name stays on the receipt. */
export const LOCAL_AI_LABEL = "Local AI";

/** The engine's structured name, the row's tool identity. */
export function turnLoadEngineName(load: TurnLoad): string {
  return load.engine?.name?.trim() || "decision";
}

export function formatProbability(p: number): string {
  return p.toFixed(2).replace(/^0(?=\.)/, "");
}

/** What the collapsed row says: the row's subject, and its operation and state. */
export function turnLoadRowSummary(row: TurnLoadRow): { title: string; operation: string; state: string } {
  const elapsed = `${row.load.elapsed_ms} ms`;
  const tools = row.load.tools.map((tool) => tool.tool);
  const subjects = [...tools];
  if (row.load.preloaded_skill) subjects.push(`skill: ${row.load.preloaded_skill.name}`);
  if (subjects.length > 0) {
    return { title: subjects.join(", "), operation: tools.length > 0 ? "offered" : "preloaded", state: elapsed };
  }
  return { title: "floor only", operation: row.load.kind?.value ?? "decided", state: elapsed };
}

/** Explain the recorded reason a tool is offered. */
export function turnLoadToolDetail(tool: TurnLoadTool): string {
  if (tool.source === TURN_LOAD_TOOL_SOURCE.REQUESTED) return "requested";
  if (tool.source === TURN_LOAD_TOOL_SOURCE.FALLBACK) return "selection unavailable";
  if (tool.source === TURN_LOAD_TOOL_SOURCE.COMPANION) return tool.with ? `with ${tool.with}` : "companion";
  return tool.p != null ? formatProbability(tool.p) : "";
}

/**
 * What the host knew about the provider's prompt cache when the turn opened:
 * a warm turn kept the standing tools and only added to them, a cold one
 * chose them again.
 */
export function turnLoadBoundaryCopy(boundary: TurnLoadBoundary): string {
  if (boundary.cache === TURN_LOAD_CACHE_STATE.WARM) {
    const idle = boundary.idle_ms != null ? ` · idle ${formatDuration(boundary.idle_ms)}` : "";
    return `Warm${idle} · earlier tools kept`;
  }
  return `Cold · ${coldReasonCopy(boundary)} · tools chosen again`;
}

function coldReasonCopy(boundary: TurnLoadBoundary): string {
  switch (boundary.reason) {
    case TURN_LOAD_COLD_REASON.FIRST_TURN:
      return "first turn";
    case TURN_LOAD_COLD_REASON.UNCACHED:
      return "this provider keeps no prompt cache";
    case TURN_LOAD_COLD_REASON.IDLE: {
      const idle = formatDuration(boundary.idle_ms ?? 0);
      return boundary.cold_after_ms != null
        ? `idle ${idle}, past the ${formatDuration(boundary.cold_after_ms)} the cache keeps`
        : `idle ${idle}`;
    }
    case TURN_LOAD_COLD_REASON.MODEL_CHANGED:
      return "model changed";
    case TURN_LOAD_COLD_REASON.NOT_RESIDENT:
      return "model unloaded";
    default:
      return "prompt cache gone";
  }
}
