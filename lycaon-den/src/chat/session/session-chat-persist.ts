import type { DenAppStateV1 } from "../../../shared/app-state-types.ts";
import type {
  Message,
  MessageContentPart,
  BlueprintSummary,
  QueueDraft,
  Session,
  TurnClock,
  TurnLoad,
  WorkerTask,
  WorkflowRun,
  WorkflowSummary,
} from "../../api/types.ts";
import { MESSAGE_ROLE } from "../../api/vocab.generated.ts";
import type { PendingCheckpoint } from "../checkpoint/checkpoint-model.ts";
import { isRecord } from "../../utils/type-guards.ts";
import { lastSeenStoreRevision } from "../../platform/connection/health.ts";
import {
  getAppStateSnapshot,
  persistAppState,
} from "../../store/app-state-snapshot.ts";
import {
  getSessionChatCache,
  putSessionChatCache,
} from "./session-chat-cache.ts";
import { isPendingSessionId } from "./session-scope.ts";
import type { SessionChatScope, SessionChatSnapshot } from "./session-chat-snapshot.ts";
import { cachedProjectsFromRegistry } from "../../store/boot-cache-model.ts";
import {
  materializeTranscriptWindow,
  residentPageOrds,
  TRANSCRIPT_RESIDENT_ORD_BUDGET,
  TRANSCRIPT_TAIL_BUDGET,
  type TranscriptWindow,
} from "../transcript/layout/transcript-window.ts";
import { noteTranscriptAnnouncementBaseline } from "../transcript/presentation/transcript-live-announcement.ts";

/** Session snapshot stored without derived message rows. */
/** Worker transcripts stay in memory; a restored run hydrates from the host. */
export type PersistedSessionChatSnapshot = Omit<
  SessionChatSnapshot,
  "messages" | "workerTranscripts"
> & {
  storeRevisionAtPersist: number | null;
};

function parseScope(value: unknown): SessionChatScope | null {
  if (!isRecord(value)) return null;
  const projectId =
    typeof value.projectId === "string" ? value.projectId.trim() : "";
  const sessionId =
    typeof value.sessionId === "string" ? value.sessionId.trim() : "";
  if (!projectId || !sessionId) return null;
  return { projectId, sessionId };
}

function parseSession(value: unknown): Session | null {
  if (!isRecord(value)) return null;
  const id = typeof value.id === "string" ? value.id.trim() : "";
  const projectId = typeof value.project_id === "string" ? value.project_id.trim() : "";
  if (!id || !projectId) return null;
  return value as unknown as Session;
}

const VALID_MESSAGE_ROLES = new Set<string>(Object.values(MESSAGE_ROLE));

const OPTIONAL_PART_TEXT = [
  "source", "media_type", "attachment_kind", "artifact_id", "blob_id", "path", "root_id",
  "reference_kind", "hit_kind", "source_ref", "source_session_id",
] as const satisfies readonly (keyof MessageContentPart)[];

/** The transcript trims these fields while drawing, so one of another type would stop the whole chat. */
function isPersistedMessagePart(value: unknown): value is MessageContentPart {
  return isRecord(value) &&
    typeof value.content === "string" &&
    OPTIONAL_PART_TEXT.every((field) => value[field] === undefined || typeof value[field] === "string");
}

function isPersistedMessageRow(value: unknown): value is Message {
  if (!isRecord(value)) return false;
  if (typeof value.id !== "string" || !value.id.trim()) return false;
  if (typeof value.role !== "string" || !VALID_MESSAGE_ROLES.has(value.role)) return false;
  if (typeof value.content !== "string") return false;
  if (value.kind !== undefined && (typeof value.kind !== "string" || !value.kind.trim())) return false;
  if (value.seq !== undefined && (typeof value.seq !== "number" || !Number.isFinite(value.seq))) return false;
  if (value.ord !== undefined && (typeof value.ord !== "number" || !Number.isFinite(value.ord))) return false;
  if (value.tool_calls !== undefined) {
    if (!Array.isArray(value.tool_calls)) return false;
    for (const call of value.tool_calls) {
      if (!isRecord(call) || typeof call.id !== "string" || typeof call.name !== "string") return false;
    }
  }
  if (value.tool_result !== undefined) {
    if (
      !isRecord(value.tool_result) ||
      typeof value.tool_result.tool_call_id !== "string" ||
      typeof value.tool_result.tool !== "string"
    ) {
      return false;
    }
  }
  if (value.content_parts !== undefined) {
    if (!Array.isArray(value.content_parts) || !value.content_parts.every(isPersistedMessagePart)) return false;
  }
  return true;
}

function parseTranscript(value: unknown): TranscriptWindow | null {
  if (!isRecord(value)) return null;
  if (!Array.isArray(value.tail) || !value.tail.every(isPersistedMessageRow)) return null;
  if (!isRecord(value.pages)) return null;
  if (typeof value.hasTailGap !== "boolean") return null;
  if (typeof value.hasMoreBefore !== "boolean") return null;
  if (typeof value.hasMoreAfter !== "boolean") return null;
  const pages: Record<string, Message[]> = {};
  for (const [key, rows] of Object.entries(value.pages)) {
    if (!Array.isArray(rows) || !rows.every(isPersistedMessageRow)) return null;
    pages[key] = rows;
  }
  return {
    tail: value.tail,
    pages,
    hasTailGap: value.hasTailGap,
    hasMoreBefore: value.hasMoreBefore,
    hasMoreAfter: value.hasMoreAfter,
  };
}

function parseQueueDraft(value: unknown): QueueDraft | undefined {
  if (!isRecord(value) || !Number.isSafeInteger(value.revision) || (value.revision as number) < 0 ||
      typeof value.hold !== "boolean" || typeof value.sending !== "boolean" || !Array.isArray(value.queue_items)) return undefined;
  if (!value.queue_items.every(item => isRecord(item) && typeof item.id === "string" &&
      typeof item.submitted_by === "string" && typeof item.text === "string" && typeof item.created_at === "string" &&
      (item.group_id === undefined || typeof item.group_id === "string"))) return undefined;
  return value as unknown as QueueDraft;
}

export function parsePersistedSessionSnapshot(
  raw: unknown,
): PersistedSessionChatSnapshot | null {
  if (!isRecord(raw)) return null;
  const scope = parseScope(raw.scope);
  const session = parseSession(raw.session);
  const transcript = parseTranscript(raw.transcript);
  if (!scope || !session || !transcript) return null;
  if (
    isPendingSessionId(scope.sessionId) ||
    session.id.trim() !== scope.sessionId ||
    session.project_id.trim() !== scope.projectId
  ) {
    return null;
  }
  if (typeof raw.touchedAt !== "number" || !Number.isFinite(raw.touchedAt)) {
    return null;
  }
  if (
    typeof raw.transcriptWatermark !== "number" ||
    !Number.isFinite(raw.transcriptWatermark)
  ) {
    return null;
  }
  if (
    !Array.isArray(raw.turnClocks) ||
    !Array.isArray(raw.turnLoads) ||
    !Array.isArray(raw.workers) ||
    !raw.workers.every((worker) => isRecord(worker) && typeof worker.label === "string" && worker.label.trim()) ||
    !Array.isArray(raw.workflowRuns) ||
    !Array.isArray(raw.workflowCatalog) ||
    !Array.isArray(raw.blueprints) ||
    !Array.isArray(raw.pendingCheckpoints)
  ) {
    return null;
  }
  if (raw.activeWorkflowRun !== undefined && !isRecord(raw.activeWorkflowRun)) {
    return null;
  }
  if (!("storeRevisionAtPersist" in raw)) return null;
  const storeRevisionAtPersist =
    raw.storeRevisionAtPersist === null
      ? null
      : typeof raw.storeRevisionAtPersist === "number" &&
          Number.isFinite(raw.storeRevisionAtPersist)
        ? raw.storeRevisionAtPersist
        : undefined;
  if (storeRevisionAtPersist === undefined) return null;
  return {
    scope,
    touchedAt: raw.touchedAt,
    session,
    queueDraft: parseQueueDraft(raw.queueDraft),
    transcript,
    transcriptWatermark: raw.transcriptWatermark,
    turnClocks: raw.turnClocks as TurnClock[],
    turnLoads: raw.turnLoads as TurnLoad[],
    workers: raw.workers as WorkerTask[],
    activeWorkflowRun: isRecord(raw.activeWorkflowRun)
      ? (raw.activeWorkflowRun as unknown as WorkflowRun)
      : undefined,
    workflowRuns: raw.workflowRuns as WorkflowRun[],
    workflowCatalog: raw.workflowCatalog as WorkflowSummary[],
    blueprints: raw.blueprints as BlueprintSummary[],
    pendingCheckpoints: raw.pendingCheckpoints as PendingCheckpoint[],
    storeRevisionAtPersist,
  };
}

/** Bound the persisted window and omit worker transcripts. */
export function trimSnapshotForPersist(
  snap: SessionChatSnapshot,
): PersistedSessionChatSnapshot {
  const pages = { ...snap.transcript.pages };
  const tailFirstPages = Object.entries(pages).sort(
    (a, b) => (b[1][0]?.ord ?? 0) - (a[1][0]?.ord ?? 0),
  );
  let trimmedPages = false;
  while (residentPageOrds(pages) > TRANSCRIPT_RESIDENT_ORD_BUDGET) {
    const evict = tailFirstPages.shift();
    if (!evict) break;
    delete pages[evict[0]];
    trimmedPages = true;
  }
  // Persistence preserves the complete bounded live tail.
  const tail = snap.transcript.tail.slice(-TRANSCRIPT_TAIL_BUDGET);
  const trimmedTail = tail.length < snap.transcript.tail.length;
  const transcript: TranscriptWindow = {
    tail,
    pages,
    hasTailGap:
      snap.transcript.hasTailGap ||
      trimmedPages ||
      (trimmedTail && Object.keys(pages).length > 0),
    // A trimmed tail always has older history.
    hasMoreBefore: snap.transcript.hasMoreBefore || trimmedTail,
    hasMoreAfter: snap.transcript.hasMoreAfter,
  };
  const { messages: _derived, workerTranscripts: _memoryOnly, ...rest } = snap;
  return {
    ...rest,
    transcript,
    storeRevisionAtPersist: lastSeenStoreRevision(),
  };
}

export function toSessionChatSnapshot(
  persisted: PersistedSessionChatSnapshot,
): SessionChatSnapshot {
  const { storeRevisionAtPersist: _, ...rest } = persisted;
  const messages = materializeTranscriptWindow(rest.transcript);
  noteTranscriptAnnouncementBaseline(rest.scope.sessionId, messages);
  return { ...rest, messages, workerTranscripts: {} };
}

export function persistedSnapshotMatchesRevision(
  revision: number | null,
): boolean {
  const persisted = parsePersistedSessionSnapshot(
    getAppStateSnapshot().lastSessionSnapshot,
  );
  if (!persisted) return false;
  if (persisted.storeRevisionAtPersist === null) return revision === null;
  if (revision === null) return true;
  return persisted.storeRevisionAtPersist === revision;
}

export async function persistLastSessionSnapshot(
  snap: SessionChatSnapshot,
): Promise<void> {
  await persistAppState({
    lastSessionSnapshot: trimSnapshotForPersist(snap),
  });
}

export async function clearPersistedLastSessionSnapshot(): Promise<void> {
  await persistAppState({ lastSessionSnapshot: undefined });
}

/** Clears the persisted boot snapshot on disk when it belongs to `scope`, preserving selection. */
export async function clearPersistedLastSessionSnapshotForScope(
  scope: SessionChatScope,
): Promise<void> {
  const projectId = scope.projectId.trim();
  const sessionId = scope.sessionId.trim();
  if (!projectId || !sessionId) return;
  const raw = getAppStateSnapshot().lastSessionSnapshot;
  const saved = isRecord(raw) ? parseScope(raw.scope) : null;
  if (saved?.projectId === projectId && saved?.sessionId === sessionId) {
    await clearPersistedLastSessionSnapshot();
  }
}

/** Shared policy for retiring a session from persisted selection and cold-boot snapshot.
 *  Retiring the selected session also drops the snapshot: with no saved session id, cold
 *  boot restores the snapshot or the project's most recent chat, as it does for app state
 *  saved before session ids were recorded. Retiring another session preserves the active
 *  selection. */
export function persistedSessionRetirePatch(
  state: Pick<DenAppStateV1, "lastActiveProjectId" | "lastActiveSessionId" | "lastSessionSnapshot">,
  scope: SessionChatScope,
): Partial<DenAppStateV1> | null {
  const projectId = scope.projectId.trim();
  const sessionId = scope.sessionId.trim();
  if (!projectId || !sessionId) return null;
  const matchesSelection =
    state.lastActiveProjectId?.trim() === projectId &&
    state.lastActiveSessionId?.trim() === sessionId;
  const saved = isRecord(state.lastSessionSnapshot)
    ? parseScope(state.lastSessionSnapshot.scope)
    : null;
  const matchesSnap = saved?.projectId === projectId && saved?.sessionId === sessionId;
  if (matchesSelection) {
    return {
      lastActiveSessionId: undefined,
      lastSessionSnapshot: undefined,
    };
  }
  if (matchesSnap) {
    return { lastSessionSnapshot: undefined };
  }
  return null;
}

/** Drops the cold-boot snapshot and persisted selection according to the shared retire policy. */
export async function forgetPersistedLastSessionSnapshot(scope: SessionChatScope): Promise<void> {
  const patch = persistedSessionRetirePatch(getAppStateSnapshot(), scope);
  if (!patch) return;
  await persistAppState(patch);
}

export function seedSessionChatCacheFromPersisted(): SessionChatScope | null {
  const persisted = parsePersistedSessionSnapshot(
    getAppStateSnapshot().lastSessionSnapshot,
  );
  if (!persisted) return null;
  if (getSessionChatCache(persisted.scope)) return persisted.scope;
  putSessionChatCache(toSessionChatSnapshot(persisted));
  return persisted.scope;
}

export async function syncCachedProjectsToDisk(
  projects: readonly import("../../api/types.ts").Project[],
): Promise<void> {
  await persistAppState({
    cachedProjects: cachedProjectsFromRegistry(projects),
  });
}
