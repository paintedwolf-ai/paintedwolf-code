import type { Message } from "../../../api/types.ts";
import type { MessageKindPresentation } from "../../../api/message-kinds.generated.ts";
import { isDraftStatusDiscarded } from "../../../api/vocab-groups.generated.ts";
import { enrichCheckpointDecision } from "../../checkpoint/approval-display.ts";
import { blueprintCardViewFromMeta } from "../../../blueprint/blueprint-card-view.ts";
import { hasLiveCommandActivities } from "../../tool/command-activity-live.ts";
import { noteToolCallShownInFlight, PROGRAM_ACTIVITY_TOOLS, shouldOmitToolPartFromTranscript, wasToolCallShownInFlight } from "../../tool/tool-transcript-visibility.ts";
import { foldFileEdits } from "../../file-edit/file-edit-fold.ts";
import { omitIndexWarmingFromTranscript } from "../../tool/activity-span-model.ts";
import { projectActivityGroups } from "./activity-group-projection.ts";
import { buildTranscriptOrder, sortItemsInOrder } from "./transcript-item-order.ts";
import { shouldShowIndexWarmingInTranscript } from "./index-warming-copy.ts";
import { toolPartFromCall, toolPartStableId } from "../../tool/tool-part-model.ts";
import { catalogOwn, presentedToolName } from "../../tool/presented-tool-name.ts";
import { TOOL_CHAT_ITEMS, TOOL_CHICKLET_TITLE_KEYS } from "../../tool/tool-presentation.generated.ts";
import { isCoordinatorDraftWire } from "./draft-model.ts";
import { isDenTranscriptMessage, isInternalTranscriptUserMessage } from "./message-transcript.ts";
import { workflowBoundaryLabel } from "../../workflow/workflow-boundary-label.ts";
import { coordinatorSlotItem } from "./coordinator-slot.ts";
import { turnLoadRows } from "../../turnload/turn-load-rows.ts";
import { projectUserMessageParts } from "../content/user-message-parts.ts";
import { type TranscriptItem, type RawTranscriptItem, type DisplayTranscriptItem, type TranscriptBuildOptions } from "./transcript-item-model.ts";
import { messagePresentation } from "./message-presentation.ts";
import {
  MESSAGE_KIND,
  MESSAGE_ROLE,
  MESSAGE_VISIBILITY,
  TOOL_RESULT_OUTCOME,
} from "../../../api/vocab.generated.ts";
import { TOOL_CHAT_ITEM } from "../../tool/tool-presentation-vocab.ts";

const MESSAGE_KIND_PRESENTATION = {
  ASSISTANT: "assistant",
  BLUEPRINT_CARD: "blueprint_card",
  HIDDEN: "hidden",
  HOST_NOTICE: "host_notice",
  INDEX_WARMING: "index_warming",
  PROGRESS_COMPLETE: "progress_complete",
  PROGRESS_UPDATE: "progress_update",
  TOOL: "tool",
  USER: "user",
  WORKFLOW_BOUNDARY: "workflow_boundary",
  WORKFLOW_EXPLAIN: "workflow_explain",
  WORKFLOW_FEEDBACK: "workflow_feedback",
} as const satisfies Record<string, MessageKindPresentation>;

function fallbackTranscriptItem(msg: Message): Extract<TranscriptItem, { kind: "fallback" }> {
  return {
    kind: "fallback",
    key: msg.id,
    role: msg.role,
    messageKind: msg.kind?.trim() || undefined,
    text: msg.content,
  };
}

type TranscriptToolBuildOpts = {
  verboseMode: boolean;
  sessionId?: string;
};

function toolChatItem(toolName: string) {
  return catalogOwn(TOOL_CHAT_ITEMS, presentedToolName(toolName));
}

/** The check-in's own words: the argument its catalog entry titles the call with. */
function checkInTextKey(toolName: string): string | undefined {
  return catalogOwn(TOOL_CHICKLET_TITLE_KEYS, presentedToolName(toolName))?.[0];
}

type ToolMessageIndex = {
  messages: Map<string, Message>;
  results: Map<string, Set<string>>;
};

function indexToolMessages(messages: readonly Message[]): ToolMessageIndex {
  const index: ToolMessageIndex = { messages: new Map(), results: new Map() };
  for (const message of messages) {
    if (!index.messages.has(message.id)) index.messages.set(message.id, message);
    const result = message.role === MESSAGE_ROLE.TOOL ? message.tool_result : undefined;
    const parent = result?.assistant_message_id?.trim();
    const call = result?.tool_call_id?.trim();
    if (!parent || !call) continue;
    let calls = index.results.get(parent);
    if (!calls) index.results.set(parent, calls = new Set());
    calls.add(call);
  }
  return index;
}

function appendRunningToolsForAssistant(
  index: ToolMessageIndex,
  msg: Message,
  items: RawTranscriptItem[],
  renderedToolKeys: Set<string>,
  opts: TranscriptToolBuildOpts,
): void {
  if (!msg.tool_calls?.length) return;
  // Calls show once the host commits their row, after its note is settled.
  if (msg.visibility === MESSAGE_VISIBILITY.INTERNAL) return;
  // Calls of a discarded draft settle without a result.
  if (isDraftStatusDiscarded(msg.draft_status)) return;
  for (let callIndex = 0; callIndex < msg.tool_calls.length; callIndex++) {
    const call = msg.tool_calls[callIndex]!;
    const wireId = call.id?.trim();
    if (!wireId) continue;
    const stableId = toolPartStableId(msg.id, call);
    if (renderedToolKeys.has(stableId)) continue;
    const hasResult = index.results.get(msg.id.trim())?.has(wireId);
    if (hasResult) continue;
    if (!call.name?.trim()) continue;
    // A check-in note is drawn once the host records it.
    if (toolChatItem(call.name) === TOOL_CHAT_ITEM.NOTE) continue;
    const sessionId = opts.sessionId;
    const shownInFlight = sessionId !== undefined && !opts.verboseMode &&
      PROGRAM_ACTIVITY_TOOLS.has(call.name.toLowerCase()) &&
      (wasToolCallShownInFlight(sessionId, stableId) || hasLiveCommandActivities(sessionId, wireId));
    if (shouldOmitToolPartFromTranscript(undefined, call.name, { ...opts, shownInFlight })) {
      continue;
    }
    const part = toolPartFromCall(
      call,
      undefined,
      msg.id,
      msg.workflow_run_id,
      { message: msg, index: callIndex },
    );
    if (sessionId && shownInFlight) {
      noteToolCallShownInFlight(sessionId, stableId);
      part.shownInFlight = true;
    }
    renderedToolKeys.add(stableId);
    items.push({ kind: "tool", key: part.id, part, batchOrder: callIndex });
  }
}

function appendToolResultRow(
  index: ToolMessageIndex,
  msg: Message,
  items: RawTranscriptItem[],
  renderedToolKeys: Set<string>,
  opts: TranscriptToolBuildOpts,
): void {
  const parent = index.messages.get(msg.tool_result?.assistant_message_id?.trim() ?? "");
  const assistant = parent?.role === MESSAGE_ROLE.ASSISTANT ? parent : undefined;
  // The assistant row renders calls without results.
  const toolCallId = msg.tool_result?.tool_call_id?.trim();
  const toolName = msg.tool_result?.tool?.trim();
  if (!toolCallId || !toolName) return;
  const assistantMessageId =
    assistant?.id?.trim() || msg.tool_result?.assistant_message_id?.trim();
  if (!assistantMessageId) return;
  const callIndex =
    assistant?.tool_calls?.findIndex((row) => row.id?.trim() === toolCallId) ?? -1;
  const call = {
    id: toolCallId,
    name: toolName,
    args: msg.tool_result?.tool_args ?? {},
  };
  const stableId = toolPartStableId(assistantMessageId, call);
  if (renderedToolKeys.has(stableId)) return;
  const decision = msg.tool_result?.checkpoint_decision;
  // A refused check-in reached no one; it stays the call it was.
  if (toolChatItem(toolName) === TOOL_CHAT_ITEM.NOTE && msg.tool_result?.outcome === TOOL_RESULT_OUTCOME.COMPLETED) {
    const recorded = assistant && callIndex >= 0 ? assistant.tool_calls![callIndex] : undefined;
    const args = recorded?.args ?? call.args;
    const textKey = checkInTextKey(toolName);
    const text = textKey ? args[textKey] : undefined;
    const reference = recorded?.args_ref ?? msg.tool_result?.tool_args_ref;
    renderedToolKeys.add(stableId);
    items.push({
      kind: "assistant",
      key: msg.id,
      text: typeof text === "string" ? text.trim() : "",
      note: {
        needsReply: args.needs_reply === true,
        ...(reference && textKey
          ? { retainedArgs: { reference, messageId: recorded?.args_ref ? assistantMessageId : msg.id, textKey } }
          : {}),
      },
    });
    return;
  }
  const report = msg.tool_result?.worker_report;
  if (report) {
    // The host accepted this close-out: it is the round's answer, not an activity.
    renderedToolKeys.add(stableId);
    items.push({
      kind: "assistant",
      key: msg.id,
      text: report.report.brief?.trim() ?? "",
      grounding: report.grounding,
    });
    return;
  }
  const shownInFlight = opts.sessionId !== undefined && wasToolCallShownInFlight(opts.sessionId, stableId);
  if (!shouldOmitToolPartFromTranscript(msg, call.name, { ...opts, shownInFlight })) {
    const part = toolPartFromCall(
      call,
      msg,
      assistantMessageId,
      assistant?.workflow_run_id ?? msg.workflow_run_id,
      assistant && callIndex >= 0 ? { message: assistant, index: callIndex } : undefined,
    );
    if (shownInFlight) part.shownInFlight = true;
    renderedToolKeys.add(stableId);
    items.push({
      kind: "tool",
      key: part.id,
      part,
      batchOrder: callIndex >= 0 ? callIndex : undefined,
    });
  }
  if (decision) {
    items.push({
      kind: "checkpoint",
      key: `checkpoint:${decision.checkpoint_id}`,
      parentMessageId: assistantMessageId,
      call: { tool: toolName, index: Math.max(callIndex, 0), resultMessageId: msg.id },
      toolCallId,
      meta: enrichCheckpointDecision(decision, call, msg.tool_result),
    });
  }
}

function applyVerboseTranscriptVisibility(
  items: readonly RawTranscriptItem[],
  opts: TranscriptBuildOptions,
): RawTranscriptItem[] {
  let visible = [...items];
  if (!shouldShowIndexWarmingInTranscript(opts.verboseMode)) {
    visible = omitIndexWarmingFromTranscript(visible);
  }
  if (opts.verboseMode !== true) {
    visible = visible.filter((item) => item.kind !== "draft");
  }
  return visible;
}

/** Apply visibility, then project raw activity into interval activity groups. */
export function finalizeTranscriptItems(
  items: readonly RawTranscriptItem[],
  opts?: TranscriptBuildOptions,
): DisplayTranscriptItem[] {
  let visible = applyVerboseTranscriptVisibility(items, opts ?? {});
  const order = opts?.order ?? buildTranscriptOrder(opts?.messages ?? [], { verboseMode: opts?.verboseMode });
  if (!opts?.order && opts?.messages) visible = sortItemsInOrder(visible, order);
  return projectActivityGroups(visible, { order });
}

/** Pair tool results with assistant calls by durable parent and call identity. */

export function messagesToTranscriptItems(
  messages: readonly Message[],
  opts?: TranscriptBuildOptions,
): RawTranscriptItem[] {
  const verboseMode = opts?.verboseMode ?? false;
  const items: RawTranscriptItem[] = [];
  const renderedToolKeys = new Set<string>();
  const toolOpts: TranscriptToolBuildOpts = {
    verboseMode,
    sessionId: opts?.sessionId,
  };
  const orderedMessages = [...messages].sort(
    (a, b) =>
      (a.ord ?? Number.MAX_SAFE_INTEGER) -
        (b.ord ?? Number.MAX_SAFE_INTEGER) ||
      a.id.localeCompare(b.id),
  );

  const toolIndex = indexToolMessages(orderedMessages);
  for (let i = 0; i < orderedMessages.length; i++) {
    const msg = orderedMessages[i]!;
    // Each row draws what its kind declares in MessageKind.yaml.
    const presentation = messagePresentation(msg);
    if (presentation === MESSAGE_KIND_PRESENTATION.HIDDEN) continue;

    if (presentation === MESSAGE_KIND_PRESENTATION.TOOL) {
      const promotion = msg.tool_result?.promotion_previews;
      if (promotion?.length) {
        items.push({
          kind: "worker_file_edit",
          key: `worker-file-edit:${msg.id}`,
          anchorMessageId: msg.id,
          folds: foldFileEdits(promotion.map((snapshot, index) => ({
            key: `${msg.id}:${index}`,
            toolCallId: msg.tool_result?.tool_call_id,
            messageId: msg.id,
            snapshot,
            tool: "promote_overlay",
            ts: msg.created_at,
          }))),
          ts: msg.created_at,
        });
      }
      appendToolResultRow(
        toolIndex,
        msg,
        items,
        renderedToolKeys,
        toolOpts,
      );
      continue;
    }

    // Boundaries precede draft classification and retain transcript visibility.
    if (presentation === MESSAGE_KIND_PRESENTATION.WORKFLOW_BOUNDARY) {
      if (!isDenTranscriptMessage(msg)) continue;
      items.push({
        kind: "workflow_boundary",
        key: msg.id,
        label: workflowBoundaryLabel(msg.workflow_boundary),
      });
      continue;
    }

    const internalCoordinatorRow =
      msg.role === MESSAGE_ROLE.ASSISTANT &&
      msg.visibility === MESSAGE_VISIBILITY.INTERNAL &&
      isCoordinatorDraftWire(msg);

    if (!isDenTranscriptMessage(msg) && !internalCoordinatorRow) {
      continue;
    }

    if (presentation === MESSAGE_KIND_PRESENTATION.BLUEPRINT_CARD) {
      const meta = msg.blueprint;
      if (meta) {
        items.push({
          kind: "blueprint_card",
          key: msg.id,
          meta,
          content: msg.content,
          view: blueprintCardViewFromMeta(meta),
        });
      } else {
        items.push(fallbackTranscriptItem(msg));
      }
      continue;
    }

    if (presentation === MESSAGE_KIND_PRESENTATION.PROGRESS_COMPLETE) {
      items.push({
        kind: "progress_complete",
        key: msg.id,
        steps: msg.progress_complete?.steps ?? [],
      });
      continue;
    }

    if (presentation === MESSAGE_KIND_PRESENTATION.PROGRESS_UPDATE) {
      items.push({
        kind: "progress_update",
        key: msg.id,
        initial: msg.progress_update?.initial ?? false,
        steps: msg.progress_update?.steps ?? [],
        changes: msg.progress_update?.changes ?? [],
        summary: msg.progress_update?.summary,
      });
      continue;
    }

    if (presentation === MESSAGE_KIND_PRESENTATION.WORKFLOW_FEEDBACK) {
      const meta = msg.workflow_feedback;
      if (meta?.prompt.trim()) {
        items.push({
          kind: "workflow_feedback",
          key: msg.id,
          meta,
          runId: msg.workflow_run_id,
        });
      } else {
        items.push(fallbackTranscriptItem(msg));
      }
      continue;
    }

    if (presentation === MESSAGE_KIND_PRESENTATION.WORKFLOW_EXPLAIN) {
      const meta = msg.workflow_explain;
      if (meta) {
        items.push({ kind: "workflow_explain", key: msg.id, meta, runId: msg.workflow_run_id });
      } else {
        items.push(fallbackTranscriptItem(msg));
      }
      continue;
    }

    // Index warming renders only through activity spans.
    if (presentation === MESSAGE_KIND_PRESENTATION.INDEX_WARMING) {
      if (!msg.index_warming) continue;
      if (
        !shouldShowIndexWarmingInTranscript(verboseMode)
      ) {
        continue;
      }
      items.push({
        kind: "index_warming",
        key: msg.id,
        meta: msg.index_warming,
        workflowRunId: msg.workflow_run_id,
      });
      continue;
    }

    if (presentation === MESSAGE_KIND_PRESENTATION.HOST_NOTICE) {
      items.push({ kind: "host_notice", key: msg.id, code: msg.host_signal_id?.trim() ?? "", text: msg.content });
      continue;
    }

    if (
      presentation === MESSAGE_KIND_PRESENTATION.USER &&
      (msg.content.trim() || (msg.artifact_ids?.length ?? 0) > 0 ||
        projectUserMessageParts(msg.content, msg.content_parts).copyText.trim())
    ) {
      if (isInternalTranscriptUserMessage(msg)) continue;
      const artifactIds = (msg.artifact_ids ?? []).map((id) => id.trim()).filter(Boolean);
      items.push({
        kind: "user",
        key: msg.id,
        text: msg.content,
        contentParts: msg.content_parts,
        artifactIds: artifactIds.length > 0 ? artifactIds : undefined,
        ...(msg.kind === MESSAGE_KIND.WORKER_ASSIGNMENT ? { from: "coordinator" as const } : {}),
      });
      continue;
    }

    if (presentation === MESSAGE_KIND_PRESENTATION.ASSISTANT) {
      const slotItem = coordinatorSlotItem(msg);
      if (slotItem) {
        items.push(slotItem);
        appendRunningToolsForAssistant(
          toolIndex,
          msg,
          items,
          renderedToolKeys,
          toolOpts,
        );
        continue;
      }
      if (msg.content.trim()) {
        items.push({
          kind: "assistant",
          key: msg.id,
          text: msg.content,
          grounding: msg.grounding,
          navigationRefs: msg.navigation_refs,
        });
      }
      appendRunningToolsForAssistant(
        toolIndex,
        msg,
        items,
        renderedToolKeys,
        toolOpts,
      );
      continue;
    }

    // Preserve visible rows without a specialized card.
    items.push(fallbackTranscriptItem(msg));
  }

  // Decision rows anchor to the assistant row whose calls they decided for.
  for (const row of turnLoadRows(orderedMessages, opts?.turnLoads)) {
    items.push({ kind: "turn_load", key: row.key, row });
  }

  return items;
}
