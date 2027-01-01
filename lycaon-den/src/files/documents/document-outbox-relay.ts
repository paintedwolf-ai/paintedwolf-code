import type { EditorDocument } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { documentResidency, documentResourceKey, documentOpeningReservation } from "./document-residency.ts";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { clientIdentity, prepareClientIdentity } from "../../platform/connection/client-identity.ts";
import { deliverDocumentCommand, resumeDocumentCommands } from "./document-command.ts";
import { documentOutbox, recoveryBytes, readReservedRecovery, type DocumentOutbox, type OutboxRecord } from "./document-outbox.ts";
import { DocumentReplica } from "./document-replica.ts";
import { carryEndedEdits, isPendingRecord, type OpenDocuments } from "./document-ended-edits.ts";

type DeliveryAttempt = {
  incarnation: string;
  signature: string;
  client: LycaonClient;
  failures: number;
  retryAt: number;
  revision?: number;
  /** The path whose next opening can take the edits of this ended document. */
  waitsFor?: { projectId: string; rootId: string; path: string };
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

/** An opened file can take the edits of an ended document that did not fit without a tab. */
export function wakeEndedEdits(document: EditorDocument, outbox = documentOutbox()): void {
  for (const attempt of deliveryAttempts(outbox).values()) {
    const place = attempt.waitsFor;
    if (place?.projectId === document.project_id && place.rootId === document.root_id && place.path === document.path) attempt.retryAt = 0;
  }
}

/** Pending work follows document identity even when its tab closed or path moved. */
export async function relayDocumentOutbox(projectId: string | undefined, client: LycaonClient,
  resident: (id: string) => boolean, outbox: DocumentOutbox = documentOutbox(), stopped = () => false, synchronized?: (document: EditorDocument) => void,
  open: OpenDocuments = { replica: () => undefined, at: () => undefined }): Promise<void> {
  await prepareClientIdentity();
  if (stopped()) return;
  const state = deliveryAttempts(outbox);
  itemLoop: for (const item of await outbox.list(projectId)) {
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
    let observedRecords: OutboxRecord[] = [];
    const opened = () => !isResident && resident(item.documentId);
    const relinquished = () => stopped() || opened();
    try {
      const records = await readReservedRecovery(outbox, item.documentId, reservation);
      if (stopped()) return;
      if (opened()) continue;
      observedRecords = records;
      await reservation.expand(1024 * 1024 + recoveryBytes(records) * 2);
      if (stopped()) return;
      if (opened()) continue;
      const pending = records.filter(isPendingRecord);
      if (pending.length === 0) { state.delete(item.documentId); continue; }
      if (isResident && !pending.some(record => record.kind === "command" && !record.historyBase)) continue;
      const signature = pending.map((record) => "operationId" in record ? record.operationId : "").sort().join(":");
      if (attempt.signature !== signature || attempt.client !== client) {
        Object.assign(attempt, { signature, client, failures: 0, retryAt: 0 });
      }
      if (attempt.retryAt > Date.now()) continue;
      let document = await client.createEditorDocumentSnapshot(projectId, item.documentId, { client_id: clientIdentity() });
      if (stopped()) return;
      if (opened()) continue;
      attempt.revision = Math.max(attempt.revision ?? 0, document.revision);
      document = (await resumeDocumentCommands(client, document, outbox, records, () => readReservedRecovery(outbox, item.documentId, reservation), relinquished)).document;
      if (stopped()) return;
      if (opened()) continue;
      if (isResident) { state.delete(item.documentId); continue; }
      for (const command of pending) {
        if (stopped()) return;
        if (resident(item.documentId)) continue itemLoop;
        if (command.kind !== "command" || !command.historyBase || command.clientId === clientIdentity()) continue;
        const accepted = await deliverDocumentCommand(client, command, outbox);
        if (stopped()) return;
        if (resident(item.documentId)) continue itemLoop;
        if (accepted.revision >= document.revision) document = accepted;
      }
      if (stopped()) return;
      if (resident(item.documentId)) continue;
      const latestRecords = await readReservedRecovery(outbox, item.documentId, reservation);
      if (stopped()) return;
      if (resident(item.documentId)) continue;
      observedRecords = latestRecords;
      replica = new DocumentReplica(document, () => client, () => undefined, outbox, undefined, attempt.incarnation, undefined, false);
      await replica.initialize(latestRecords);
      attempt.revision = Math.max(attempt.revision ?? 0, replica.accepted.revision);
      if (stopped()) return;
      if (resident(item.documentId)) continue;
      await replica.flush();
      if (stopped()) return;
      if (resident(item.documentId)) continue;
      if (!replica.pendingCount) synchronized?.(replica.accepted);
      attempt.failures = 0;
      attempt.retryAt = 0;
    } catch (error) {
      if (stopped()) return;
      if (opened()) continue;
      if (error instanceof LycaonApiError && error.code === API_ERROR_CODE.EDITOR_DOCUMENT_NOT_FOUND) {
        // The document ended. Its records leave storage only once the typed text
        // is somewhere else, and only those that were read for it.
        try {
          await replica?.close();
          replica = undefined;
          if (!isResident) {
            observedRecords = await readReservedRecovery(outbox, item.documentId, reservation);
            if (stopped()) return;
            if (opened()) continue;
            if (!(await carryEndedEdits(client, projectId, observedRecords, open))) {
              Object.assign(attempt, { waitsFor: item, retryAt: Infinity });
              continue;
            }
          } else {
            // The open tab sets its own edits aside.
            observedRecords = observedRecords.filter(record => record.kind === "command" && !record.historyBase);
          }
          const remaining = observedRecords.length > 0
            ? await outbox.retireUnchanged(item.documentId, observedRecords)
            : 0;
          if (remaining === 0) state.delete(item.documentId);
          continue;
        } catch {
          // Fall through to backoff below so attempt state is preserved for retry.
        }
      }
      attempt.failures++;
      attempt.retryAt = Date.now() + Math.min(60_000, 5_000 * 2 ** Math.min(attempt.failures - 1, 4));
    } finally {
      try { await replica?.close(); } finally { reservation.release(); }
    }
  }
}

export function startDocumentOutboxRelay(client: () => LycaonClient | null,
  open: OpenDocuments, synchronized?: (document: EditorDocument) => void): () => void {
  let stopped = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const run = async () => {
    try {
      const connected = client();
      if (connected) await relayDocumentOutbox(undefined, connected, id => !!open.replica(id), undefined, () => stopped || client() !== connected, synchronized, open);
    } finally {
      if (!stopped) timer = setTimeout(() => { void run().catch(() => undefined); }, 5_000);
    }
  };
  void run().catch(() => undefined);
  return () => { stopped = true; clearTimeout(timer); };
}
