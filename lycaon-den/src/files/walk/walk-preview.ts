import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceWalkTurnSummary } from "../../api/types.ts";
import { createBoundedDebouncedAsyncScheduler } from "../../store/coalesced-async.ts";

type Listener = { messageId: string; notify: (summary: SourceWalkTurnSummary | null) => void };
type Preview = {
  client: LycaonClient;
  clientEpoch: number;
  projectId: string;
  sessionId: string;
  listeners: Set<Listener>;
  scheduler: ReturnType<typeof createBoundedDebouncedAsyncScheduler>;
};
const previews = new Set<Preview>();
const [cardRevision, advanceCardRevision] = createSignal(0);

/** Cached turn summaries include empty results. */
type SessionAnswers = {
  client: LycaonClient;
  clientEpoch: number;
  invalidationEpoch: number;
  projectId: string;
  sessionId: string;
  summaries: Map<string, SourceWalkTurnSummary | null>;
  /** Turns answered since the last source change. */
  fresh: Set<string>;
};

/** Maximum retained sessions after cards unmount. */
const ANSWERED_SESSION_MEMORY = 16;

// Cached answers preserve row height when virtualized cards remount.
const answers = new Map<string, SessionAnswers>();

function sessionKey(projectId: string, sessionId: string): string {
  return `${projectId}\0${sessionId}`;
}

function trimInactiveAnswers(): void {
  if (answers.size <= ANSWERED_SESSION_MEMORY) return;
  const mounted = new Set([...previews].map((preview) => sessionKey(preview.projectId, preview.sessionId)));
  for (const key of answers.keys()) {
    if (mounted.has(key)) continue;
    answers.delete(key);
    if (answers.size <= ANSWERED_SESSION_MEMORY) break;
  }
}

function sessionAnswers(projectId: string, sessionId: string, client: LycaonClient): SessionAnswers {
  const key = sessionKey(projectId, sessionId);
  let record = answers.get(key);
  if (!record) {
    record = {
      client,
      clientEpoch: 1,
      invalidationEpoch: 0,
      projectId,
      sessionId,
      summaries: new Map(),
      fresh: new Set<string>(),
    };
  } else if (record.client !== client) {
    const hadVisibleCard = [...record.summaries.values()].some((summary) => Boolean(summary?.steps));
    record.client = client;
    record.clientEpoch += 1;
    record.invalidationEpoch += 1;
    record.summaries.clear();
    record.fresh.clear();
    for (const preview of [...previews]) {
      if (preview.projectId === projectId && preview.sessionId === sessionId && preview.client !== client) {
        preview.scheduler.cancel();
        previews.delete(preview);
      }
    }
    if (hadVisibleCard) advanceCardRevision((value) => value + 1);
  }
  answers.delete(key);
  answers.set(key, record);
  trimInactiveAnswers();
  return record;
}

/** The host's last answer for a turn; undefined until it has answered. */
export function cachedWalkPreview(
  projectId: string, sessionId: string, messageId: string,
): SourceWalkTurnSummary | null | undefined {
  return answers.get(sessionKey(projectId, sessionId))?.summaries.get(messageId);
}

export function hasWalkPreviewCard(projectId: string, sessionId: string, messageId: string): boolean {
  cardRevision();
  return Boolean(cachedWalkPreview(projectId, sessionId, messageId)?.steps);
}

/** Cards share bounded requests for their visible turn summaries. */
export function subscribeWalkPreview(
  client: LycaonClient, projectId: string, sessionId: string, messageId: string,
  notify: Listener["notify"],
): () => void {
  const record = sessionAnswers(projectId, sessionId, client);
  const activeClientEpoch = record.clientEpoch;
  let preview = [...previews].find(
    (entry) =>
      entry.client === client &&
      entry.clientEpoch === activeClientEpoch &&
      entry.projectId === projectId &&
      entry.sessionId === sessionId,
  );
  if (!preview) {
    const entry: Preview = {
      client, clientEpoch: activeClientEpoch, projectId, sessionId, listeners: new Set(),
      scheduler: createBoundedDebouncedAsyncScheduler(async () => {
        const ids = [...new Set([...entry.listeners].map((listener) => listener.messageId))];
        if (ids.length === 0) return;
        const currentBefore = answers.get(sessionKey(projectId, sessionId));
        if (!currentBefore || currentBefore.client !== client || currentBefore.clientEpoch !== entry.clientEpoch) {
          return;
        }
        const startInvalidationEpoch = currentBefore.invalidationEpoch;
        try {
          const fetched = new Map<string, SourceWalkTurnSummary>();
          for (let start = 0; start < ids.length; start += 100) {
            const rows = await client.getProjectSourceWalkSummary(projectId, sessionId, ids.slice(start, start + 100));
            for (const row of rows) fetched.set(row.message_id, row);
            const afterBatch = answers.get(sessionKey(projectId, sessionId));
            if (
              entry.listeners.size === 0 ||
              !afterBatch ||
              afterBatch.client !== client ||
              afterBatch.clientEpoch !== entry.clientEpoch
            ) {
              return;
            }
          }
          const latest = answers.get(sessionKey(projectId, sessionId));
          if (!latest || latest.client !== client || latest.clientEpoch !== entry.clientEpoch) {
            return;
          }
          const stillFresh = latest.invalidationEpoch === startInvalidationEpoch;
          let visibilityChanged = false;
          for (const id of ids) {
            if (Boolean(latest.summaries.get(id)?.steps) !== Boolean(fetched.get(id)?.steps)) visibilityChanged = true;
            latest.summaries.set(id, fetched.get(id) ?? null);
            if (stillFresh) latest.fresh.add(id);
          }
          if (visibilityChanged) advanceCardRevision((value) => value + 1);
          for (const listener of entry.listeners) listener.notify(latest.summaries.get(listener.messageId) ?? null);
        } catch {
          // Failed refreshes preserve the cached preview.
        }
      }, 400, 2000),
    };
    preview = entry;
    previews.add(entry);
  }
  const held = preview;
  const listener = { messageId, notify };
  held.listeners.add(listener);
  notify(record.summaries.get(messageId) ?? null);
  // Source changes invalidate cached answers.
  if (!record.fresh.has(messageId)) held.scheduler.schedule();
  return () => {
    held.listeners.delete(listener);
    if (held.listeners.size === 0) {
      held.scheduler.cancel();
      previews.delete(held);
      trimInactiveAnswers();
    }
  };
}

export function refreshWalkPreviews(projectId: string, sessionId?: string): void {
  const pid = projectId.trim();
  const sid = sessionId?.trim();
  for (const record of answers.values()) {
    if (record.projectId === pid && (sid === undefined || record.sessionId === sid)) {
      record.invalidationEpoch += 1;
      record.fresh.clear();
    }
  }
  for (const preview of previews) {
    if (preview.projectId === pid && (sid === undefined || preview.sessionId === sid)) preview.scheduler.schedule();
  }
}

export function resetWalkPreviewsForTests(): void {
  for (const preview of previews) preview.scheduler.cancel();
  previews.clear();
  answers.clear();
}
