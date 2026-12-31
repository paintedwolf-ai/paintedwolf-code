import type { DocumentOutbox, OutboxInventoryEntry, OutboxRecord } from "../files/documents/document-outbox.ts";

/** Durable transactions and body-free inventory for collaboration tests. */
export function memoryDocumentOutbox(
  records = new Map<string, OutboxRecord>(),
  retained = new Map<string, Set<string>>(),
): DocumentOutbox {
  const key = (record: OutboxRecord) => `${record.documentId}:${record.clientId}:${record.kind === "checkpoint" ? "checkpoint" : `${record.kind}:${record.operationId}`}`;
  const bytes = (entries: OutboxRecord[]) => JSON.stringify(entries).length * 2;
  const outbox: DocumentOutbox = {
    list: async projectId => {
      const inventory = new Map<string, OutboxInventoryEntry>();
      for (const record of records.values()) {
        if (projectId !== undefined && record.projectId !== projectId) continue;
        const entries = [...records.values()].filter(item => item.documentId === record.documentId);
        inventory.set(record.documentId, {
          documentId: record.documentId, projectId: record.projectId, rootId: record.rootId, path: record.path, fileId: record.fileId,
          bytes: bytes(entries), synchronized: entries.every(item => item.kind === "checkpoint" && item.synchronized === true),
          retainedClients: [...retained.get(record.documentId) ?? []],
        });
      }
      return [...inventory.values()];
    },
    inspect: async id => (await outbox.list()).find(entry => entry.documentId === id),
    read: async (id, maxBytes) => {
      const entries = [...records.values()].filter(record => record.documentId === id);
      if (maxBytes !== undefined && bytes(entries) > maxBytes) throw new Error("Recovery exceeds its reservation.");
      return structuredClone(entries);
    },
    commit: async (entries, remove = [], retention) => {
      const next = new Map(records);
      for (const record of entries) next.set(key(record), structuredClone(record));
      for (const record of remove) next.delete(key(record));
      const acknowledged = new Set(entries.flatMap(record => record.kind === "update" && record.acknowledged ? [record.operationId] : []));
      const formatFinished = remove.some(record => record.kind === "format");
      const documentId = entries[0]?.documentId ?? remove[0]?.documentId ?? retention?.document.documentId;
      for (const [id, record] of next) {
        if (record.documentId !== documentId || record.kind !== "checkpoint" || !record.pendingOperations || (!acknowledged.size && !formatFinished)) continue;
        const pendingOperations = record.pendingOperations.filter(id => !acknowledged.has(id));
        const hasFormat = [...next.values()].some(item => item.documentId === documentId && item.kind === "format");
        next.set(id, { ...record, pendingOperations, synchronized: record.synchronized || (!pendingOperations.length && !hasFormat && (record.pendingOperations.length > 0 || formatFinished)) });
      }
      if (retention) {
        const id = retention.document.documentId;
        const clients = new Set(retained.get(id));
        if (retention.retained) {
          if (![...next.values()].some(record => record.kind === "checkpoint" && record.documentId === id && record.clientId === retention.clientId)) throw new Error("Missing covering checkpoint.");
          clients.add(retention.clientId);
        } else clients.delete(retention.clientId);
        retained.set(id, clients);
      }
      const clients = documentId === undefined ? undefined : retained.get(documentId);
      for (const client of [...clients ?? []]) {
        if (![...next.values()].some(record => record.kind === "checkpoint" && record.documentId === documentId && record.clientId === client)) clients?.delete(client);
      }
      records.clear();
      for (const [id, record] of next) records.set(id, record);
    },
    retireUnchanged: async (documentId, expected) => {
      for (const record of expected) {
        if (record.documentId !== documentId) {
          throw new Error("An editor transaction must belong to one document.");
        }
      }
      const sameJson = (a: unknown, b: unknown): boolean => {
        if (Object.is(a, b)) return true;
        if (typeof a !== typeof b || a === null || b === null || typeof a !== "object") return false;
        if (Array.isArray(a) || Array.isArray(b)) {
          return Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((v, i) => sameJson(v, b[i]));
        }
        const objA = a as Record<string, unknown>, objB = b as Record<string, unknown>;
        const keysA = Object.keys(objA).filter((k) => objA[k] !== undefined);
        const keysB = Object.keys(objB).filter((k) => objB[k] !== undefined);
        return keysA.length === keysB.length && keysA.every((k) => Object.prototype.hasOwnProperty.call(objB, k) && sameJson(objA[k], objB[k]));
      };
      const expectedByKey = new Map(expected.map((record) => [key(record), record]));
      let removedAny = false;
      let removedFormat = false;
      const next = new Map(records);
      for (const [id, stored] of records) {
        if (stored.documentId !== documentId) continue;
        const candidate = expectedByKey.get(id);
        if (candidate && sameJson(stored, candidate)) {
          next.delete(id);
          removedAny = true;
          if (stored.kind === "format") removedFormat = true;
        }
      }
      const surviving = [...next.values()].filter((r) => r.documentId === documentId);
      if (removedAny) {
        if (removedFormat) {
          const hasFormat = surviving.some((r) => r.kind === "format");
          for (const [id, record] of next) {
            if (record.documentId !== documentId || record.kind !== "checkpoint" || !record.pendingOperations) continue;
            if (record.pendingOperations.length === 0 && !hasFormat && !record.synchronized) {
              next.set(id, { ...record, synchronized: true });
            }
          }
        }
        const clients = retained.get(documentId);
        if (clients) {
          for (const client of [...clients]) {
            if (!surviving.some((r) => r.kind === "checkpoint" && r.clientId === client)) {
              clients.delete(client);
            }
          }
          if (clients.size === 0) retained.delete(documentId);
        }
        records.clear();
        for (const [id, record] of next) records.set(id, record);
      }
      return surviving.length;
    },
    put: record => outbox.commit([record]),
    remove: record => outbox.commit([], [record]),
  };
  return outbox;
}
