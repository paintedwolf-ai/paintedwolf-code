import type { EditorDocument } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { documentResidency, documentResourceKey, documentOpeningReservation } from "./document-residency.ts";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { clientIdentity, prepareClientIdentity } from "../../platform/connection/client-identity.ts";
import { deliverDocumentCommand, resumeDocumentCommands } from "./document-command.ts";
import { documentOutbox, recoveryBytes, readReservedRecovery, type DocumentOutbox, type OutboxRecord } from "./document-outbox.ts";
import { DocumentReplica } from "./document-replica.ts";

function outboxRecordKey(record: OutboxRecord): string {
  return `${record.documentId}:${record.clientId}:${record.kind === "checkpoint" ? "checkpoint" : `${record.kind}:${record.operationId}`}`;
}

function snapshotOutboxRecords(records: readonly OutboxRecord[]): Map<string, string> {
  return new Map(records.map((record) => [outboxRecordKey(record), JSON.stringify(record)]));
}

type DeliveryAttempt = {
  incarnation: string;
  signature: string;
  client: LycaonClient;
  failures: number;
  retryAt: number;
  revision?: number;
};
const attempts = new WeakMap<DocumentOutbox, Map<string, DeliveryAttempt>>();

function deliveryAttempts(outbox: DocumentOutbox): Map<string, DeliveryAttempt> {
  let state = attempts.get(outbox);
  if (!state) { state = new Map(); attempts.set(outbox, state); }
  return state;
}

export function wakeDocumentOutbox(documentId: string, revision: number, outbox = documentOutbox()): void {
  const attempt = deliveryAttempts(outbox).get(documentId);
  if (attempt && (attempt.revision === undefined || revision > attempt.revision)) {
    attempt.revision = revision;
    attempt.retryAt = 0;
  }
}

/** Pending work follows document identity even when its tab closed or path moved. */
export async function relayDocumentOutbox(projectId: string | undefined, client: LycaonClient,
  resident: (id: string) => boolean, outbox: DocumentOutbox = documentOutbox(), stopped = () => false, synchronized?: (document: EditorDocument) => void): Promise<void> {
  await prepareClientIdentity();
  if (stopped()) return;
  const state = deliveryAttempts(outbox);
  for (const item of await outbox.list(projectId)) {
    const projectId = item.projectId;
    if (stopped()) return;
    if (item.synchronized === true) { state.delete(item.documentId); continue; }
    const previous = state.get(item.documentId);
    if (previous?.client === client && previous.retryAt > Date.now()) continue;
    const isResident = resident(item.documentId);
    const reservation = await documentResidency.acquire(documentResourceKey(projectId, { documentId: item.documentId }), documentOpeningReservation(), "background", () => !stopped() && (isResident || !resident(item.documentId)));
    if (!reservation) continue;
    if (stopped()) { reservation.release(); return; }
    let replica: DocumentReplica | undefined;
    let attempt = previous;
    if (!attempt || attempt.client !== client) {
      attempt = { incarnation: crypto.randomUUID(), signature: "", client, failures: 0, retryAt: 0 };
      state.set(item.documentId, attempt);
    }
    let observedRecords = new Map<string, string>();
    const relinquished = () => stopped() || (!isResident && resident(item.documentId));
    try {
      const records = await readReservedRecovery(outbox, item.documentId, reservation);
      if (relinquished()) return;
      observedRecords = snapshotOutboxRecords(records);
      await reservation.expand(1024 * 1024 + recoveryBytes(records) * 2);
      if (relinquished()) return;
      const pending = records.filter((record) => record.kind === "format" || (record.kind === "update" && !record.acknowledged) || (record.kind === "command" && !record.result));
      if (pending.length === 0) { state.delete(item.documentId); continue; }
      if (isResident && !pending.some(record => record.kind === "command" && !record.historyBase)) continue;
      const signature = pending.map((record) => "operationId" in record ? record.operationId : "").sort().join(":");
      if (attempt.signature !== signature || attempt.client !== client) {
        Object.assign(attempt, { signature, client, failures: 0, retryAt: 0 });
      }
      if (attempt.retryAt > Date.now()) continue;
      let document = await client.createEditorDocumentSnapshot(projectId, item.documentId, { client_id: clientIdentity() });
      if (relinquished()) return;
      attempt.revision = Math.max(attempt.revision ?? 0, document.revision);
      document = (await resumeDocumentCommands(client, document, outbox, records, () => readReservedRecovery(outbox, item.documentId, reservation))).document;
      if (relinquished()) return;
      if (isResident) { state.delete(item.documentId); continue; }
      for (const command of pending) {
        if (stopped() || resident(item.documentId)) return;
        if (command.kind !== "command" || !command.historyBase || command.clientId === clientIdentity()) continue;
        const accepted = await deliverDocumentCommand(client, command, outbox);
        if (stopped() || resident(item.documentId)) return;
        if (accepted.revision >= document.revision) document = accepted;
      }
      if (stopped() || resident(item.documentId)) continue;
      const latestRecords = await readReservedRecovery(outbox, item.documentId, reservation);
      if (stopped() || resident(item.documentId)) continue;
      observedRecords = snapshotOutboxRecords(latestRecords);
      replica = new DocumentReplica(document, () => client, () => undefined, outbox, undefined, attempt.incarnation, undefined, false);
      await replica.initialize(latestRecords);
      attempt.revision = Math.max(attempt.revision ?? 0, replica.accepted.revision);
      if (stopped() || resident(item.documentId)) return;
      await replica.flush();
      if (stopped() || resident(item.documentId)) return;
      if (!replica.pendingCount) synchronized?.(replica.accepted);
      attempt.failures = 0;
      attempt.retryAt = 0;
    } catch (error) {
      if (relinquished()) return;
      if (error instanceof LycaonApiError && error.code === API_ERROR_CODE.EDITOR_DOCUMENT_NOT_FOUND) {
        // Retire only the exact records observed before this failure, leaving fresh or rewritten successor records intact.
        const current = await readReservedRecovery(outbox, item.documentId, reservation).catch(() => undefined);
        if (!current || relinquished()) return;
        const removable = current.filter((record) => observedRecords.get(outboxRecordKey(record)) === JSON.stringify(record));
        if (removable.length > 0) {
          await outbox.commit([], removable).catch(() => undefined);
        }
        if (removable.length === current.length) {
          state.delete(item.documentId);
        }
        continue;
      }
      attempt.failures++;
      attempt.retryAt = Date.now() + Math.min(60_000, 5_000 * 2 ** Math.min(attempt.failures - 1, 4));
    } finally {
      try { await replica?.close(); } finally { reservation.release(); }
    }
  }
}

export function startDocumentOutboxRelay(client: () => LycaonClient | null,
  resident: (id: string) => boolean, synchronized?: (document: EditorDocument) => void): () => void {
  let stopped = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const run = async () => {
    try {
      const connected = client();
      if (connected) await relayDocumentOutbox(undefined, connected, resident, undefined, () => stopped || client() !== connected, synchronized);
    } finally {
      if (!stopped) timer = setTimeout(() => { void run().catch(() => undefined); }, 5_000);
    }
  };
  void run().catch(() => undefined);
  return () => { stopped = true; clearTimeout(timer); };
}
