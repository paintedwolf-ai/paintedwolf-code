import * as Y from "yjs";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeDocumentTooLarge } from "../../api/vocab-groups.generated.ts";
import type { EditorDocument, EditorReplicaFrame, RetainedReplica } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { updateDependencies } from "./document-causality.ts";
import { decodeUpdate, encodeUpdate, type DocumentOutbox, type OutboxRecord, type PendingDocumentUpdate, type ReplicaCheckpoint } from "./document-outbox.ts";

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

export type UnreadableOutboxEntry = {
  key: string;
  error: unknown;
};

type ProducedClock = { from: number; to: number };
type UpdateFootprint = {
  produced: Map<number, ProducedClock>;
  required: Map<number, number>;
};
type ParsedFootprint =
  | { ok: true; footprint: UpdateFootprint }
  | { ok: false; error: unknown };

function parseUpdateFootprint(encoded: string): ParsedFootprint {
  if (!encoded) {
    return { ok: true, footprint: { produced: new Map(), required: new Map() } };
  }
  try {
    const bytes = decodeUpdate(encoded);
    const meta = Y.parseUpdateMeta(bytes);
    const produced = new Map<number, ProducedClock>();
    for (const [client, from] of meta.from) {
      const to = meta.to.get(client) ?? from;
      if (to > from) produced.set(client, { from, to });
    }
    const required = updateDependencies(bytes);
    return { ok: true, footprint: { produced, required } };
  } catch (error) {
    return { ok: false, error };
  }
}

function recordRefusedStarts(
  footprint: UpdateFootprint,
  refusedStarts: Map<number, number>,
): void {
  for (const [client, { from }] of footprint.produced) {
    const existing = refusedStarts.get(client);
    if (existing === undefined || from < existing) {
      refusedStarts.set(client, from);
    }
  }
}

function dependsOnOrContainsRefused(
  footprint: UpdateFootprint,
  refusedStarts: ReadonlyMap<number, number>,
): boolean {
  for (const [client, refusedFrom] of refusedStarts) {
    if ((footprint.required.get(client) ?? 0) > refusedFrom) return true;
    const produced = footprint.produced.get(client);
    if (produced && produced.to > refusedFrom) return true;
  }
  return false;
}

function recordOperationIds(
  record: Pick<PendingDocumentUpdate, "operationId" | "mergedOperationIds">,
): string[] {
  return record.mergedOperationIds?.length
    ? [record.operationId, ...record.mergedOperationIds]
    : [record.operationId];
}

/**
 * Selects only the refused pending update and those that build on it
 * (directly or transitively), leaving independent pending edits intact.
 */
export function selectRefusedPendingUpdates(
  records: Iterable<PendingDocumentUpdate>,
  refusedRoot: PendingDocumentUpdate,
): { refused: PendingDocumentUpdate[]; unreadable: UnreadableOutboxEntry[] } {
  const candidates = [...records].filter((record) => !record.acknowledged);
  const refusedIds = new Set<string>(recordOperationIds(refusedRoot));
  const refusedStarts = new Map<number, number>();
  const unreadable: UnreadableOutboxEntry[] = [];
  const reportedUnreadable = new Set<string>();

  const rootParsed = parseUpdateFootprint(refusedRoot.update);
  if (rootParsed.ok) {
    recordRefusedStarts(rootParsed.footprint, refusedStarts);
  } else {
    unreadable.push({ key: `update:${refusedRoot.operationId}`, error: rootParsed.error });
  }

  const footprints = new Map<string, UpdateFootprint>();
  for (const record of candidates) {
    if (record.operationId === refusedRoot.operationId) continue;
    const parsed = parseUpdateFootprint(record.update);
    if (parsed.ok) {
      footprints.set(record.operationId, parsed.footprint);
    } else if (!reportedUnreadable.has(record.operationId)) {
      reportedUnreadable.add(record.operationId);
      unreadable.push({ key: `update:${record.operationId}`, error: parsed.error });
    }
  }

  const selectedOpIds = new Set<string>([refusedRoot.operationId]);
  let changed = true;
  while (changed) {
    changed = false;
    for (const record of candidates) {
      if (selectedOpIds.has(record.operationId)) continue;
      const opIds = recordOperationIds(record);
      const matchesOpId = opIds.some((id) => refusedIds.has(id));
      const footprint = footprints.get(record.operationId);
      if (matchesOpId || (footprint && dependsOnOrContainsRefused(footprint, refusedStarts))) {
        selectedOpIds.add(record.operationId);
        for (const id of opIds) refusedIds.add(id);
        if (footprint) recordRefusedStarts(footprint, refusedStarts);
        changed = true;
      }
    }
  }

  const refused = candidates.filter((record) => selectedOpIds.has(record.operationId));
  if (!refused.some((record) => record.operationId === refusedRoot.operationId)) {
    refused.unshift(refusedRoot);
  }
  return { refused, unreadable };
}

/**
 * Selects only foreign outbox records that contain refused operations or
 * build on them via updateDependencies, leaving independent work intact.
 * Unreadable updates count as not removable and are reported.
 */
export function selectForeignOutboxRemovals(
  stored: OutboxRecord[],
  clientId: string,
  refusedRecords: ReadonlyMap<string, PendingDocumentUpdate>,
  activeRecords: ReadonlyMap<string, PendingDocumentUpdate>,
): { removals: OutboxRecord[]; unreadable: UnreadableOutboxEntry[] } {
  if (refusedRecords.size === 0) return { removals: [], unreadable: [] };

  const refusedOpIds = new Set<string>();
  const refusedStarts = new Map<number, number>();
  const unreadable: UnreadableOutboxEntry[] = [];
  for (const record of refusedRecords.values()) {
    for (const id of recordOperationIds(record)) refusedOpIds.add(id);
    const parsed = parseUpdateFootprint(record.update);
    if (parsed.ok) {
      recordRefusedStarts(parsed.footprint, refusedStarts);
    } else {
      unreadable.push({ key: `update:${record.operationId}`, error: parsed.error });
    }
  }

  const foreignUpdates = stored.filter(
    (record): record is PendingDocumentUpdate =>
      record.kind === "update" &&
      !record.acknowledged &&
      record.clientId !== clientId &&
      !activeRecords.has(record.operationId),
  );

  const updateFootprints = new Map<string, UpdateFootprint>();
  const unreadableUpdateIds = new Set<string>();
  for (const update of foreignUpdates) {
    const parsed = parseUpdateFootprint(update.update);
    if (parsed.ok) {
      updateFootprints.set(update.operationId, parsed.footprint);
    } else {
      unreadableUpdateIds.add(update.operationId);
      unreadable.push({ key: `update:${update.operationId}`, error: parsed.error });
    }
  }

  const removedUpdateIds = new Set<string>();
  const removals: OutboxRecord[] = [];
  let changed = true;
  while (changed) {
    changed = false;
    for (const update of foreignUpdates) {
      if (removedUpdateIds.has(update.operationId) || unreadableUpdateIds.has(update.operationId)) continue;
      const opIds = recordOperationIds(update);
      const matchesOpId = opIds.some((id) => refusedOpIds.has(id));
      const footprint = updateFootprints.get(update.operationId);
      if (
        matchesOpId ||
        (footprint && dependsOnOrContainsRefused(footprint, refusedStarts))
      ) {
        removedUpdateIds.add(update.operationId);
        for (const id of opIds) refusedOpIds.add(id);
        if (footprint) recordRefusedStarts(footprint, refusedStarts);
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
    const parsed = parseUpdateFootprint(record.state);
    if (!parsed.ok) {
      unreadable.push({
        key: `checkpoint:${record.clientId}:${record.incarnation}`,
        error: parsed.error,
      });
      continue;
    }
    if (carriesRefusedOp || dependsOnOrContainsRefused(parsed.footprint, refusedStarts)) {
      removals.push(record);
    }
  }
  return { removals, unreadable };
}

/**
 * Returns the subset of refusedRecords keys whose refused operations still
 * have matching foreign records in storage.
 */
export function remainingRefusedRecordIds(
  stored: OutboxRecord[],
  clientId: string,
  refusedRecords: ReadonlyMap<string, PendingDocumentUpdate>,
  activeRecords: ReadonlyMap<string, PendingDocumentUpdate>,
): Set<string> {
  const stillPresent = new Set<string>();
  for (const [opId, record] of refusedRecords) {
    const { removals } = selectForeignOutboxRemovals(
      stored,
      clientId,
      new Map([[opId, record]]),
      activeRecords,
    );
    if (removals.length > 0) stillPresent.add(opId);
  }
  return stillPresent;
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
  recovery?: ReturnType<typeof setTimeout>;
}): void {
  clearTimeout(timers.preservation);
  clearTimeout(timers.send);
  clearTimeout(timers.checkpoint);
  clearTimeout(timers.recovery);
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

/** Joins consecutive undelivered edits of one author into one update, oldest first. */
export function mergePendingUpdates(records: readonly PendingDocumentUpdate[]): PendingDocumentUpdate {
  const mergedOperationIds = [...new Set(
    records.flatMap((record) =>
      record.mergedOperationIds?.length
        ? [record.operationId, ...record.mergedOperationIds]
        : [record.operationId],
    ),
  )];
  return {
    ...records[records.length - 1]!,
    operationId: crypto.randomUUID(),
    mergedOperationIds,
    mergedEditCount: records.reduce((sum, record) => sum + (record.mergedEditCount ?? 1), 0),
    update: encodeUpdate(Y.mergeUpdates(records.map((record) => decodeUpdate(record.update)))),
  };
}

/**
 * Removes other windows' stored edits that depend on a refused one. A record that
 * changed meanwhile is read again; what still remains after three rounds is left
 * in `refused` for the next recovery.
 */
export async function retireForeignRefusals({ outbox, documentId, clientId, refused, pending, unreadable }: {
  outbox: DocumentOutbox;
  documentId: string;
  clientId: string;
  refused: Map<string, PendingDocumentUpdate>;
  pending: ReadonlyMap<string, PendingDocumentUpdate>;
  unreadable: (entries: ReadonlyArray<UnreadableOutboxEntry>) => void;
}): Promise<{ hasForeignRemovals: boolean; complete: boolean }> {
  let hasForeignRemovals = false;
  for (let attempt = 0; refused.size > 0 && attempt < 3; attempt++) {
    const found = selectForeignOutboxRemovals(await outbox.read(documentId), clientId, refused, pending);
    unreadable(found.unreadable);
    if (found.removals.length === 0) {
      refused.clear();
      break;
    }
    hasForeignRemovals = true;
    if (await outbox.retireUnchanged(documentId, found.removals) === 0) {
      refused.clear();
      break;
    }
    const stillNeeded = remainingRefusedRecordIds(await outbox.read(documentId), clientId, refused, pending);
    for (const id of [...refused.keys()]) if (!stillNeeded.has(id)) refused.delete(id);
  }
  return { hasForeignRemovals, complete: refused.size === 0 };
}
