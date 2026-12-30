import type { Message, TurnLoad, WorkerTask, WorkflowRun } from "../../api/types.ts";
import {
  isAmbientRootRun,
  resolveLeafRun,
  runsByIdMap,
} from "../../workflow/workflow-run-stack.ts";
import { messagesToTranscriptItems } from "../transcript/projection/transcript-items.ts";
import { buildTranscriptOrder, sortItemsInOrder, transcriptItemOrdKey } from "../transcript/projection/transcript-item-order.ts";
import { type RawTranscriptItem } from "../transcript/projection/transcript-item-model.ts";
import {
  checkpointToolCallId,
  type PendingCheckpoint,
} from "../checkpoint/checkpoint-model.ts";
import { checkpointMetaFromPending } from "../checkpoint/approval-display.ts";
import { MESSAGE_ROLE } from "../../api/vocab.generated.ts";

export type ChatSpanBlock = {
  kind: "run";
  runId: string;
  /** Stable stretch identity, independent of run hydration and row visibility. */
  firstMessageId?: string;
  /** The run scroll target belongs only to its first visible stretch. */
  startMessageId?: string;
  items: RawTranscriptItem[];
  /** Ambient run; drawn with minimal transcript chrome. */
  ambientSpan?: boolean;
};

/** Catalog spans draw visible workflow boundaries and edge padding. */
export function isCatalogSpan(block: ChatSpanBlock): boolean {
  return block.runId !== "" && block.ambientSpan !== true;
}

function transcriptItemsForMessages(
  messages: readonly Message[],
  options?: ChatSpanBuildOptions,
): RawTranscriptItem[] {
  return messagesToTranscriptItems(messages, {
    verboseMode: options?.verboseMode ?? false,
    sessionId: options?.sessionId,
    turnLoads: options?.turnLoads,
  });
}

function runsByIdWithLeaf(
  runsById: ReadonlyMap<string, WorkflowRun>,
  leafRun?: WorkflowRun,
): Map<string, WorkflowRun> {
  const map = new Map(runsById);
  if (leafRun?.id) map.set(leafRun.id, leafRun);
  return map;
}

/** Pair calls and results across a child run, then place each row in its own stretch. */
function buildSpanBlocks(
  messages: readonly Message[],
  runsById: ReadonlyMap<string, WorkflowRun>,
  options?: ChatSpanBuildOptions,
): ChatSpanBlock[] {
  const blocks: ChatSpanBlock[] = [];
  const indexByMessage = new Map<string, number>();
  const messagesByRun = new Map<string, { messages: Message[]; first: ChatSpanBlock; resumed: boolean }>();
  for (const message of messages) {
    const runId = message.workflow_run_id?.trim() ?? "";
    let block = blocks.at(-1);
    if (!block || block.runId !== runId) {
      block = {
        kind: "run",
        runId,
        firstMessageId: message.id,
        items: [],
        ambientSpan: isAmbientRootRun(runsById.get(runId)),
      };
      blocks.push(block);
    }
    indexByMessage.set(message.id, blocks.length - 1);
    const bucket = messagesByRun.get(runId);
    if (bucket) {
      bucket.messages.push(message);
      if (bucket.first !== block) bucket.resumed = true;
    } else {
      messagesByRun.set(runId, { messages: [message], first: block, resumed: false });
    }
  }

  for (const { messages: bucket, first, resumed } of messagesByRun.values()) {
    const items = transcriptItemsForMessages(bucket, options);
    if (!resumed) {
      first.items = items;
      continue;
    }
    // Use the same anchors as row ordering, with a coarser position per stretch.
    const order = buildTranscriptOrder(bucket, options, (message) => indexByMessage.get(message.id) ?? 0);
    for (const item of items) {
      let block = blocks[transcriptItemOrdKey(item, order).ord];
      // A paged history can contain a result without its assistant.
      if (!block) {
        const resultId = item.kind === "tool" ? item.part.messageId
          : item.kind === "checkpoint" ? item.call?.resultMessageId : undefined;
        if (resultId) block = blocks[indexByMessage.get(resultId) ?? -1];
      }
      (block ?? first).items.push(item);
    }
  }
  if (options?.pendingCheckpoints?.length) {
    injectCheckpointItemsIntoSpanBlocks(blocks, indexByMessage, messages, options);
  }
  const visible = blocks.filter((block) => block.items.length > 0);
  const seen = new Set<string>();
  for (const block of visible) {
    if (seen.has(block.runId)) continue;
    block.startMessageId = runsById.get(block.runId)?.start_message_id;
    seen.add(block.runId);
  }
  return visible;
}

export type ChatSpanBuildOptions = {
  sessionId?: string;
  verboseMode?: boolean;
  workers?: readonly WorkerTask[];
  pendingCheckpoints?: readonly PendingCheckpoint[];
  /** Decision-engine receipts keyed by the user message that opened their turn. */
  turnLoads?: Readonly<Record<string, readonly TurnLoad[]>>;
};

function assistantAnchorForToolCall(
  messages: readonly Message[],
  toolCallId: string,
): Message | undefined {
  for (const msg of messages) {
    if (
      msg.role === MESSAGE_ROLE.ASSISTANT &&
      msg.tool_calls?.some((call) => call.id?.trim() === toolCallId)
    ) {
      return msg;
    }
  }
  for (const msg of messages) {
    const result = msg.tool_result;
    if (result?.tool_call_id?.trim() !== toolCallId) continue;
    const assistantId = result.assistant_message_id?.trim();
    if (!assistantId) continue;
    return messages.find((candidate) => candidate.id === assistantId);
  }
  return undefined;
}

function parentAnchorForChildCheckpoint(
  messages: readonly Message[],
  workers: readonly WorkerTask[],
  checkpoint: PendingCheckpoint,
): Message | undefined {
  const childId = checkpoint.sessionId.trim();
  if (!childId) return undefined;
  const jobIds = new Set<string>();
  for (const candidate of workers) {
    if (candidate.child_session_id?.trim() === childId) {
      jobIds.add(candidate.id.trim());
    }
  }
  if (jobIds.size === 0) return undefined;
  let assistantId: string | undefined;
  for (let i = messages.length - 1; i >= 0; i--) {
    const dispatch = messages[i]?.tool_result?.dispatch;
    if (!dispatch) continue;
    if (
      dispatch.child_session_id?.trim() === childId ||
      jobIds.has(dispatch.worker_id.trim())
    ) {
      assistantId = messages[i]?.tool_result?.assistant_message_id?.trim();
      if (assistantId) break;
    }
  }
  return assistantId
    ? messages.find((msg) => msg.id === assistantId)
    : undefined;
}

function latestAssistantAnchor(
  messages: readonly Message[],
): Message | undefined {
  for (let i = messages.length - 1; i >= 0; i--) {
    const msg = messages[i];
    if (msg?.role === MESSAGE_ROLE.ASSISTANT) return msg;
  }
  return undefined;
}

function pendingCheckpointItems(
  messages: readonly Message[],
  workers: readonly WorkerTask[],
  checkpoints: readonly PendingCheckpoint[],
  parentSessionId?: string,
): RawTranscriptItem[] {
  const items: RawTranscriptItem[] = [];
  const normalizedParentSession = parentSessionId?.trim() ?? "";
  for (const checkpoint of checkpoints) {
    const toolCallId = checkpointToolCallId(checkpoint);
    const childAnchor = parentAnchorForChildCheckpoint(messages, workers, checkpoint);
    const childSession =
      childAnchor !== undefined ||
      (normalizedParentSession !== "" &&
        checkpoint.sessionId.trim() !== "" &&
        checkpoint.sessionId.trim() !== normalizedParentSession);
    let anchor =
      childAnchor ??
      (toolCallId
        ? assistantAnchorForToolCall(messages, toolCallId)
        : undefined);
    if (!anchor) {
      anchor = latestAssistantAnchor(messages);
    }
    if (!anchor && messages.length > 0) {
      anchor = messages[messages.length - 1];
    }
    if (!anchor) continue;
    const index = toolCallId
      ? (anchor.tool_calls ?? []).findIndex((c) => c.id?.trim() === toolCallId)
      : -1;
    const call = index >= 0 ? anchor.tool_calls?.[index] : undefined;
    items.push({
      kind: "checkpoint",
      key: `checkpoint:${checkpoint.checkpointId}`,
      parentMessageId: anchor.id,
      ...(call?.name
        ? { call: { tool: call.name, index, ...(toolCallId ? { toolCallId } : {}) } }
        : {}),
      ...(toolCallId ? { toolCallId } : {}),
      ...(childSession ? { childSession: true } : {}),
      meta: checkpointMetaFromPending(checkpoint, call),
    });
  }
  return items;
}

function injectCheckpointItemsIntoSpanBlocks(
  blocks: readonly ChatSpanBlock[],
  indexByMessage: ReadonlyMap<string, number>,
  messages: readonly Message[],
  options: ChatSpanBuildOptions,
): void {
  const existingKeys = new Set(blocks.flatMap((block) => block.items.map((item) => item.key)));
  const candidates = pendingCheckpointItems(
    messages, options.workers ?? [], options.pendingCheckpoints ?? [], options.sessionId,
  );
  const changed = new Set<ChatSpanBlock>();
  for (const item of candidates) {
    if (item.kind !== "checkpoint" || existingKeys.has(item.key)) continue;
    const block = blocks[indexByMessage.get(item.parentMessageId) ?? -1];
    if (!block) continue;
    block.items.push(item);
    changed.add(block);
    existingKeys.add(item.key);
  }
  if (!changed.size) return;
  const order = buildTranscriptOrder(messages, options);
  for (const block of changed) block.items = sortItemsInOrder(block.items, order);
}

/** Builds spans from row run ids without waiting for run hydration. */
export function buildChatTranscriptBlocks(
  messages: readonly Message[],
  runs: readonly WorkflowRun[],
  activeRun: WorkflowRun | undefined,
  options?: ChatSpanBuildOptions,
): ChatSpanBlock[] {
  if (messages.length === 0) return [];
  const runMap = runsByIdWithLeaf(
    runsByIdMap(runs),
    resolveLeafRun(activeRun, runs),
  );
  const ordered = [...messages].sort(
    (a, b) => (a.ord ?? Number.MAX_SAFE_INTEGER) - (b.ord ?? Number.MAX_SAFE_INTEGER),
  );
  return buildSpanBlocks(ordered, runMap, options);
}

export function scrollTargetForRun(run: WorkflowRun): string | undefined {
  return run.start_message_id ?? undefined;
}
