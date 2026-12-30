import * as Y from "yjs";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeDocumentTooLarge } from "../../api/vocab-groups.generated.ts";
import type { EditorDocument, EditorReplicaFrame, RetainedReplica } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { decodeUpdate, encodeUpdate, type OutboxRecord, type PendingDocumentUpdate, type ReplicaCheckpoint } from "./document-outbox.ts";

export const REMOTE = Symbol("accepted document update");
export const HUMAN_COMMAND = Symbol("accepted human document command");
/** This window's own preserved edits, replayed into undo history after an interruption. */
export const RECOVERED_LOCAL = Symbol("recovered local document update");
export const LOCAL = Symbol("local document command");
export const SEND_DELAY_MS = 40;
/** Undo history is captured once typing pauses; text durability never waits for it. */
export const CHECKPOINT_IDLE_MS = 2000;
/** Un-checkpointed update bytes that force a checkpoint at the next preservation. */
export const CHECKPOINT_BYTES = 4 * 1024 * 1024;
export const MAX_PENDING_ENCODED_BYTES = 16 * 1024 * 1024;
export const EPOCH_REFUSAL = "The document started a new history on the host, so your unsynchronized edits were set aside. Undo restores them.";

export function refusalMessage(error: LycaonApiError, count: number): string {
  const edits = count === 1 ? "edit" : `${count} edits`;
  if (isApiErrorCodeDocumentTooLarge(error.code)) {
    return `The host refused your last ${edits}: the file would exceed the 4 MiB editor limit. Undo restores the refused text.`;
  }
  if (error.code === API_ERROR_CODE.EDITOR_DOCUMENT_NOT_FOUND) {
    return `The host no longer has this document, so your last ${edits} could not be delivered. Undo restores the text.`;
  }
  return `The host refused your last ${edits} (${error.message}). Undo restores the refused text.`;
}

export type ReplicaStatus = "preserving" | "pending" | "accepted" | "error";
/** The chat focused while typing; the host records that chat's turn when it accepts the text. */
export type DocumentAuthorContext = { sessionId: string };

/** Completes a projected frame from its checkpoint and shares the decoded state with the replica. */
export function decodeDocumentState(document: EditorDocument, base?: ReplicaCheckpoint): { confirmed: Y.Doc; text: string } {
  const confirmed = new Y.Doc();
  if (base && base.documentId === document.id && base.epoch === document.epoch) Y.applyUpdate(confirmed, decodeUpdate(base.synchronized ? base.state : base.confirmed.crdt_update), REMOTE);
  Y.applyUpdate(confirmed, decodeUpdate(document.crdt_update), REMOTE);
  return { confirmed, text: confirmed.getText("text").toString() };
}

/** A synchronized checkpoint lets the host return only the missing state. */
export function retainedCheckpointIdentity(checkpoint: ReplicaCheckpoint): RetainedReplica | undefined {
  if (!checkpoint.synchronized) return undefined;
  return { document_id: checkpoint.documentId, epoch: checkpoint.epoch,
    state_vector: encodeUpdate(Y.encodeStateVectorFromUpdate(decodeUpdate(checkpoint.state))), base_sha256: "" };
}

export function estimateReplicaBytes(params: {
  savedBaseLength: number;
  textLength: number;
  historyBytes: number;
  historyLines: number;
  checkpointBytes: number;
  records: Iterable<PendingDocumentUpdate>;
}): number {
  let pendingBytes = 0;
  for (const record of params.records) {
    pendingBytes += record.update.length * 2;
  }
  return 65536 + params.savedBaseLength * 2 + params.textLength * 12 + params.historyBytes + params.historyLines * 16 + params.checkpointBytes + pendingBytes;
}

type ClockRange = { start: number; end: number };

function addClockRange(
  spans: Map<number, ClockRange[]>,
  client: number,
  start: number,
  len: number,
): void {
  if (len <= 0) return;
  let list = spans.get(client);
  if (!list) {
    list = [];
    spans.set(client, list);
  }
  list.push({ start, end: start + len });
}

function spansContain(
  spans: ReadonlyMap<number, ClockRange[]>,
  client: number,
  clock: number,
): boolean {
  const list = spans.get(client);
  if (!list) return false;
  for (const range of list) {
    if (clock >= range.start && clock < range.end) return true;
  }
  return false;
}

function spansOverlap(
  spans: ReadonlyMap<number, ClockRange[]>,
  client: number,
  start: number,
  len: number,
): boolean {
  if (len <= 0) return false;
  const list = spans.get(client);
  if (!list) return false;
  const end = start + len;
  for (const range of list) {
    if (start < range.end && end > range.start) return true;
  }
  return false;
}

function collectUpdateSpans(encoded: string, spans: Map<number, ClockRange[]>): void {
  if (!encoded) return;
  try {
    const decoded = Y.decodeUpdate(decodeUpdate(encoded));
    for (const struct of decoded.structs) {
      addClockRange(spans, struct.id.client, struct.id.clock, struct.length);
    }
  } catch {
    // Malformed update bytes cannot contribute causal spans.
  }
}

function updateTouchesSpans(
  encoded: string,
  spans: ReadonlyMap<number, ClockRange[]>,
): boolean {
  if (!encoded || spans.size === 0) return false;
  try {
    const decoded = Y.decodeUpdate(decodeUpdate(encoded));
    for (const struct of decoded.structs) {
      if (spansOverlap(spans, struct.id.client, struct.id.clock, struct.length)) {
        return true;
      }
      if (struct instanceof Y.Item) {
        if (struct.origin && spansContain(spans, struct.origin.client, struct.origin.clock)) {
          return true;
        }
        if (struct.rightOrigin && spansContain(spans, struct.rightOrigin.client, struct.rightOrigin.clock)) {
          return true;
        }
      }
    }
    for (const [client, items] of decoded.ds.clients) {
      for (const item of items) {
        if (spansOverlap(spans, client, item.clock, item.len)) return true;
      }
    }
  } catch {
    return false;
  }
  return false;
}

/**
 * Selects only foreign outbox records that contain refused operations or
 * demonstrably build on them, leaving independent work of other windows intact.
 */
export function selectForeignOutboxRemovals(
  stored: OutboxRecord[],
  clientId: string,
  refusedRecords: ReadonlyMap<string, PendingDocumentUpdate>,
  activeRecords: ReadonlyMap<string, PendingDocumentUpdate>,
): OutboxRecord[] {
  if (refusedRecords.size === 0) return [];

  const refusedOpIds = new Set<string>(refusedRecords.keys());
  const refusedSpans = new Map<number, ClockRange[]>();
  for (const record of refusedRecords.values()) {
    collectUpdateSpans(record.update, refusedSpans);
  }

  const foreignUpdates = stored.filter(
    (record): record is PendingDocumentUpdate =>
      record.kind === "update" &&
      !record.acknowledged &&
      record.clientId !== clientId &&
      !activeRecords.has(record.operationId),
  );

  const removedUpdateIds = new Set<string>();
  const removals: OutboxRecord[] = [];
  let changed = true;
  while (changed) {
    changed = false;
    for (const update of foreignUpdates) {
      if (removedUpdateIds.has(update.operationId)) continue;
      if (
        refusedOpIds.has(update.operationId) ||
        updateTouchesSpans(update.update, refusedSpans)
      ) {
        removedUpdateIds.add(update.operationId);
        refusedOpIds.add(update.operationId);
        collectUpdateSpans(update.update, refusedSpans);
        removals.push(update);
        changed = true;
      }
    }
  }

  for (const record of stored) {
    if (record.kind !== "checkpoint" || record.clientId === clientId) continue;
    const carriesRefusedOp = Boolean(
      record.pendingOperations?.some((opId) => refusedOpIds.has(opId)),
    );
    if (carriesRefusedOp || updateTouchesSpans(record.state, refusedSpans)) {
      removals.push(record);
    }
  }
  return removals;
}

export function normalizeAcceptedDocument(
  confirmedSnapshot: EditorDocument,
  frame: EditorDocument | EditorReplicaFrame,
): EditorDocument {
  const acceptedFrame: EditorDocument = { ...confirmedSnapshot, ...frame };
  const { base_content: _base, command_history: _command, ...metadata } = acceptedFrame;
  return { ...confirmedSnapshot, ...metadata, crdt_update: "", state_vector: "" };
}

export function clearReplicaTimers(timers: {
  preservation?: ReturnType<typeof setTimeout>;
  send?: ReturnType<typeof setTimeout>;
  checkpoint?: ReturnType<typeof setTimeout>;
  presence?: ReturnType<typeof setTimeout>;
  recovery?: ReturnType<typeof setTimeout>;
  heartbeat?: ReturnType<typeof setInterval>;
}): void {
  clearTimeout(timers.preservation);
  clearTimeout(timers.send);
  clearTimeout(timers.checkpoint);
  clearTimeout(timers.presence);
  clearTimeout(timers.recovery);
  clearInterval(timers.heartbeat);
}

export function buildRefusalCommitPlan(params: {
  replicaId?: number;
  checkpoint?: ReplicaCheckpoint;
  retired: PendingDocumentUpdate[];
  hasForeignRemovals: boolean;
  captureCheckpoint: () => ReplicaCheckpoint;
  historyRevision: number;
  checkpointBytes: number;
  sequence: number;
  outboxAddress: { documentId: string; projectId: string; rootId: string; fileId: string; path: string };
  clientId: string;
}) {
  const ownRetired = params.retired.filter((record) => record.clientId === params.clientId);
  const replacement = params.replicaId && (params.checkpoint || params.retired.length || params.hasForeignRemovals)
    ? { checkpoint: params.captureCheckpoint(), revision: params.historyRevision, bytes: params.checkpointBytes, sequence: params.sequence }
    : undefined;
  const writes = replacement ? [replacement.checkpoint] : [];
  const removals: OutboxRecord[] = [
    ...ownRetired,
    ...(!replacement && params.checkpoint ? [params.checkpoint] : []),
  ];
  const retention = !replacement && params.checkpoint
    ? { document: params.outboxAddress, clientId: params.clientId, retained: false }
    : undefined;
  return { replacement, writes, removals, retention };
}
