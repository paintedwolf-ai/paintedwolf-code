import { createSignal } from "solid-js";
import type {
  PersistedUnfinishedRewind,
  UnfinishedRewindsPatch,
} from "../../../shared/app-state-types.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { Message, Project, RewindSessionResponse } from "../../api/types.ts";
import { refreshSessionSnapshot } from "../../api/session-snapshot-refresh.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import {
  flushAppState,
  getAppStateSnapshot,
  patchUnfinishedRewinds,
} from "../../store/app-state-snapshot.ts";
import {
  sameComposerAttachment,
  type ComposerPendingAttachment,
} from "../composer/composer-attachments.ts";
import { pendingAttachmentsForSession } from "../composer/composer-attachment-store.ts";
import { composerDraftForSession } from "../composer/composer-drafts.ts";
import {
  clearComposerDocumentAttachments,
  removeComposerDocumentAttachment,
  replaceComposerDocumentDraft,
  stageComposerMutation,
} from "../composer/composer-document-store.ts";
import { restorePendingAttachments } from "../transcript/content/restore-attachments.ts";
import { projectUserMessageParts } from "../transcript/content/user-message-parts.ts";
import { applySessionTranscriptSnapshot } from "../session/session-transcript-hydrate.ts";
import { MESSAGE_KIND, MESSAGE_ROLE, MESSAGE_VISIBILITY } from "../../api/vocab.generated.ts";

/** Recovery actions rewind an ask and restore its composer draft. */
export type RecoveryAction = "edit" | "rewind";

export type RecoveryTarget = {
  /** Reused when a response or transcript refresh is interrupted. */
  operationId: string;
  action: RecoveryAction;
  messageId: string;
  /** Prompt text restored into the composer. */
  text: string;
};

/** Rewind anchors are visible user messages. */
export function isRewindAnchor(msg: Message): boolean {
  return msg.role === MESSAGE_ROLE.USER && msg.visibility !== MESSAGE_VISIBILITY.INTERNAL
    && msg.kind !== MESSAGE_KIND.WORKFLOW_BOUNDARY && msg.kind !== MESSAGE_KIND.USER_CONTINUATION;
}

/** Return the newest rewind anchor. */
export function lastRewindAnchorId(
  messages: readonly Message[],
): string | null {
  for (let i = messages.length - 1; i >= 0; i--) {
    const msg = messages[i];
    if (msg && isRewindAnchor(msg)) return msg.id;
  }
  return null;
}

export type RunRewindDeps = {
  client: LycaonClient;
  appStore: AppStore;
  projectId: string;
  sessionId: string;
  projectDir: string;
  projects: readonly Project[];
  /** Optional liveness guard checked before applying post-commit local state. */
  shouldApply?: () => boolean;
};

type RewindStagingState =
  | { ok: true }
  | { ok: false; reason: string };

export type RewindRestorationState = {
  /** Authoritative response from the already-committed host rewind. */
  response: RewindSessionResponse;
  /** Destination captured when the rewind started. */
  destination: { projectId: string; sessionId: string };
  /** Prose-only prompt restored from the host, or null if projection failed. */
  restoredPrompt: string | null;
  /** Fallback text passed by the caller for legacy unstructured responses. */
  fallbackText: string;
  /** Composer draft observed before host rewind started. */
  preRewindDraft: string;
  /** Attachment IDs observed in the composer before host rewind started. */
  preRewindAttachmentIds: readonly string[];
  /** Rebuilt pending attachments for the composer (stable IDs across retries). */
  pending: ComposerPendingAttachment[];
  /** Whether attachment metadata has been successfully parsed at least once. */
  rebuilt: boolean;
  /** Number of attachment chips on the rewound ask that could not be rebuilt. */
  droppedCount: number;
  /** Labels of attachment chips that could not be rebuilt when available. */
  droppedLabels?: readonly string[];
  /** Outcome of local composer attachment staging. */
  staging: RewindStagingState;
  /** Whether transcript reload and hydration succeeded after host commit. */
  transcriptRefreshed: boolean;
  /** Whether the restored draft was applied (or a newer user edit was preserved). */
  draftRestored: boolean;
  /** Whether prior composer attachments were verified cleared. */
  attachmentsCleared: boolean;
  /** True when the user edited the composer while post-commit restoration was running. */
  userEditedDuringRestore: boolean;
};

/** Positive check that the live composer holds exactly the intended restored attachments. */
export function hasIntendedAttachmentSet(
  sessionId: string,
  expected: readonly ComposerPendingAttachment[],
): boolean {
  const actual = pendingAttachmentsForSession(sessionId);
  if (actual.length !== expected.length) return false;
  return expected.every((item) =>
    actual.some((candidate) => candidate.id === item.id || sameComposerAttachment(candidate, item)),
  );
}

export function isRewindRestorationComplete(
  state: RewindRestorationState,
): boolean {
  return (
    state.transcriptRefreshed &&
    state.restoredPrompt !== null &&
    state.draftRestored &&
    state.attachmentsCleared &&
    state.rebuilt &&
    state.staging.ok &&
    state.droppedCount === 0
  );
}

/** True when at least one incomplete post-commit step can still be retried. */
export function hasRetryableRewindWork(
  state: RewindRestorationState,
): boolean {
  return (
    !state.transcriptRefreshed ||
    state.restoredPrompt === null ||
    !state.draftRestored ||
    !state.attachmentsCleared ||
    !state.rebuilt ||
    !state.staging.ok
  );
}

/** Committed rewind receipts stay replayable on the host for 24 hours. */
const REWIND_HOST_RETENTION_MS = 24 * 60 * 60 * 1000;

/** Message shown when an unfinished rewind is older than 24h or has an invalid/future timestamp. */
export const EXPIRED_REWIND_MESSAGE =
  "This rewind is older than 24 hours and may have already completed on the host. The original message text cannot be brought back. Reload the chat to see its current state.";

function pendingRewindMessage(autoSendAfterRewind?: boolean): string {
  return autoSendAfterRewind
    ? "A rewind of this chat was started and has not been finished here. Confirming will run the rewind if it has not happened yet, restore the message, and send it again."
    : "A rewind of this chat was started and has not been finished here. Confirming will run the rewind if it has not happened yet and restore the message.";
}

/** True when a persisted rewind timestamp is missing, in the future, or at least 24 hours old. */
export function isRewindExpired(
  savedAt: number | undefined,
  now = Date.now(),
): boolean {
  if (typeof savedAt !== "number" || !Number.isFinite(savedAt) || savedAt <= 0) {
    return true;
  }
  return savedAt > now || now - savedAt >= REWIND_HOST_RETENTION_MS;
}

function hydratePersistedRewind(
  entry: PersistedUnfinishedRewind,
  now: number,
): UnfinishedRewind {
  const target: RecoveryTarget = {
    action: entry.action,
    messageId: entry.messageId,
    operationId: entry.operationId,
    text: "",
  };
  if (!isRewindExpired(entry.savedAt, now)) {
    return {
      phase: "pending_host",
      projectId: entry.projectId,
      sessionId: entry.sessionId,
      target,
      planDigest: entry.planDigest,
      autoSendAfterRewind: entry.autoSendAfterRewind,
      savedAt: entry.savedAt,
      running: false,
      dialogOpen: false,
      error: pendingRewindMessage(entry.autoSendAfterRewind),
    };
  }
  return {
    phase: "expired_after_reload",
    projectId: entry.projectId,
    sessionId: entry.sessionId,
    target,
    savedAt: entry.savedAt,
    running: false,
    dialogOpen: false,
    error: EXPIRED_REWIND_MESSAGE,
  };
}

/** Per-chat state for a rewind from draft confirmation through host commit and local restore. */
export type UnfinishedRewind =
  | {
      phase: "draft";
      projectId: string;
      sessionId: string;
      target: RecoveryTarget;
      autoSendAfterRewind?: boolean;
      running: boolean;
      dialogOpen: boolean;
      error: string | null;
    }
  | {
      phase: "pending_host";
      projectId: string;
      sessionId: string;
      target: RecoveryTarget;
      planDigest: string;
      autoSendAfterRewind?: boolean;
      savedAt?: number;
      running: boolean;
      dialogOpen: boolean;
      error: string | null;
    }
  | {
      phase: "committed_local";
      projectId: string;
      sessionId: string;
      target: RecoveryTarget;
      planDigest?: string;
      state: RewindRestorationState;
      autoSendAfterRewind?: boolean;
      savedAt?: number;
      running: boolean;
      dialogOpen: boolean;
      error: string | null;
    }
  | {
      phase: "expired_after_reload";
      projectId: string;
      sessionId: string;
      target: RecoveryTarget;
      savedAt: number;
      running: boolean;
      dialogOpen: boolean;
      error: string | null;
    };

export function isSentOrCommittedRewind(
  record: UnfinishedRewind | null | undefined,
): record is Extract<
  UnfinishedRewind,
  { phase: "pending_host" | "committed_local" | "expired_after_reload" }
> {
  return (
    record?.phase === "pending_host" ||
    record?.phase === "committed_local" ||
    record?.phase === "expired_after_reload"
  );
}

export function isActiveUnfinishedRewind(
  record: UnfinishedRewind | null | undefined,
): record is UnfinishedRewind {
  return (
    record !== null &&
    record !== undefined &&
    (record.running || isSentOrCommittedRewind(record))
  );
}

const [unfinishedTick, setUnfinishedTick] = createSignal(0);
const unfinishedBySession = new Map<string, UnfinishedRewind>();

export function unfinishedRewindForSession(
  sessionId: string,
): UnfinishedRewind | null {
  unfinishedTick();
  return unfinishedBySession.get(sessionId) ?? null;
}

export function isSameUnfinishedRecord(
  sessionId: string,
  operationId: string,
): boolean {
  const current = unfinishedBySession.get(sessionId);
  return current !== undefined && current.target.operationId === operationId;
}

export function setUnfinishedRewind(record: UnfinishedRewind): void {
  const prior = unfinishedBySession.get(record.sessionId);
  const priorPersisted = getAppStateSnapshot().unfinishedRewinds?.[record.sessionId];
  const savedAt =
    record.phase === "draft"
      ? undefined
      : (record.savedAt ??
          (prior && prior.phase !== "draft" ? prior.savedAt : undefined) ??
          priorPersisted?.savedAt ??
          Date.now());

  const stored: UnfinishedRewind =
    record.phase === "pending_host" || record.phase === "committed_local"
      ? { ...record, savedAt }
      : record;
  unfinishedBySession.set(record.sessionId, stored);

  if (stored.phase === "pending_host") {
    void patchUnfinishedRewinds({
      [stored.sessionId]: {
        projectId: stored.projectId,
        sessionId: stored.sessionId,
        action: stored.target.action,
        messageId: stored.target.messageId,
        operationId: stored.target.operationId,
        planDigest: stored.planDigest,
        ...(stored.autoSendAfterRewind ? { autoSendAfterRewind: true } : {}),
        savedAt: savedAt!,
      },
    }).catch(() => undefined);
  } else if (stored.phase === "committed_local") {
    const planDigest = stored.planDigest ?? priorPersisted?.planDigest;
    if (planDigest) {
      void patchUnfinishedRewinds({
        [stored.sessionId]: {
          projectId: stored.projectId,
          sessionId: stored.sessionId,
          action: stored.target.action,
          messageId: stored.target.messageId,
          operationId: stored.target.operationId,
          planDigest,
          ...(stored.autoSendAfterRewind ? { autoSendAfterRewind: true } : {}),
          savedAt: savedAt!,
        },
      }).catch(() => undefined);
    }
  } else if (stored.phase === "draft" && priorPersisted) {
    void patchUnfinishedRewinds({ [stored.sessionId]: null }).catch(() => undefined);
  }
  setUnfinishedTick((n) => n + 1);
}

/** Reopens an unfinished running, sent, or committed rewind for this chat and returns true when blocked. */
export function reopenUnfinishedRewindIfActive(sessionId: string): boolean {
  const existing = unfinishedBySession.get(sessionId);
  if (!isActiveUnfinishedRewind(existing)) return false;
  if (!existing.dialogOpen) {
    unfinishedBySession.set(sessionId, { ...existing, dialogOpen: true });
    setUnfinishedTick((n) => n + 1);
  }
  return true;
}

/** Persists removal of a single session's rewind record and flushes it to disk before returning. */
export async function clearPersistedUnfinishedRewind(sessionId: string): Promise<void> {
  const persisted = patchUnfinishedRewinds({ [sessionId]: null });
  await Promise.all([persisted, flushAppState()]);
}

export function clearUnfinishedRewind(sessionId: string): void {
  const deletedMem = unfinishedBySession.delete(sessionId);
  const hadPersisted = Boolean(getAppStateSnapshot().unfinishedRewinds?.[sessionId]);
  if (hadPersisted) {
    void patchUnfinishedRewinds({ [sessionId]: null }).catch(() => undefined);
  }
  if (deletedMem || hadPersisted) setUnfinishedTick((n) => n + 1);
}

export function clearUnfinishedRewindsForProject(projectId: string): void {
  const id = projectId.trim();
  if (!id) return;
  let changed = false;
  const diskDeletes: UnfinishedRewindsPatch = {};
  for (const [sessionId, record] of unfinishedBySession) {
    if (record.projectId === id) {
      unfinishedBySession.delete(sessionId);
      changed = true;
    }
  }
  const saved = getAppStateSnapshot().unfinishedRewinds;
  if (saved) {
    for (const [sessionId, entry] of Object.entries(saved)) {
      if (entry.projectId === id) {
        diskDeletes[sessionId] = null;
        changed = true;
      }
    }
  }
  if (Object.keys(diskDeletes).length > 0) {
    void patchUnfinishedRewinds(diskDeletes).catch(() => undefined);
  }
  if (changed) setUnfinishedTick((n) => n + 1);
}

/** Hydrate persisted unfinished rewinds on boot; reloaded records are never running. */
export function syncUnfinishedRewindsFromSnapshot(now = Date.now()): void {
  unfinishedBySession.clear();
  const saved = getAppStateSnapshot().unfinishedRewinds;
  if (saved) {
    for (const [sessionId, entry] of Object.entries(saved)) {
      if (!sessionId || !entry) continue;
      unfinishedBySession.set(sessionId, hydratePersistedRewind(entry, now));
    }
  }
  setUnfinishedTick((n) => n + 1);
}

/** Reconcile peer-window app-state updates without clobbering any rewind running in this window. */
export function reconcileUnfinishedRewindsFromSnapshot(now = Date.now()): void {
  const saved = getAppStateSnapshot().unfinishedRewinds ?? {};
  let changed = false;

  for (const [sessionId, local] of unfinishedBySession) {
    if (local.phase === "draft") continue;
    if (!(sessionId in saved)) {
      if (local.running) {
        if (local.phase !== "expired_after_reload" && local.autoSendAfterRewind) {
          unfinishedBySession.set(sessionId, { ...local, autoSendAfterRewind: false });
          changed = true;
        }
        continue;
      }
      unfinishedBySession.delete(sessionId);
      changed = true;
    }
  }

  for (const [sessionId, entry] of Object.entries(saved)) {
    if (!sessionId || !entry) continue;
    const local = unfinishedBySession.get(sessionId);
    if (local?.running) {
      if (
        local.target.operationId !== entry.operationId &&
        local.phase !== "expired_after_reload" &&
        local.autoSendAfterRewind
      ) {
        unfinishedBySession.set(sessionId, { ...local, autoSendAfterRewind: false });
        changed = true;
      }
      continue;
    }
    if (local && local.target.operationId === entry.operationId) {
      if (isRewindExpired(entry.savedAt, now) && local.phase !== "expired_after_reload") {
        unfinishedBySession.set(sessionId, hydratePersistedRewind(entry, now));
        changed = true;
      }
      continue;
    }
    unfinishedBySession.set(sessionId, hydratePersistedRewind(entry, now));
    changed = true;
  }

  if (changed) setUnfinishedTick((n) => n + 1);
}

/** Safe user-facing summary of an incomplete post-commit restoration. */
export function rewindIncompleteMessage(
  state: RewindRestorationState,
): string {
  if (!state.transcriptRefreshed) {
    return "The rewind completed, but the chat transcript could not be refreshed. Retry to finish restoring.";
  }
  if (state.restoredPrompt === null) {
    return "The rewind completed, but the restored prompt could not be read. Retry to finish restoring.";
  }
  if (!state.draftRestored) {
    return "The rewind completed, but the composer draft could not be restored. Retry to finish restoring.";
  }
  if (!state.attachmentsCleared) {
    return "The rewind completed, but prior attachments could not be cleared. Retry to finish restoring.";
  }
  if (!state.rebuilt) {
    return "The rewind completed, but restored attachments could not be read. Retry to finish restoring.";
  }
  if (!state.staging.ok) {
    return state.staging.reason
      ? `The rewind completed, but attachments could not be restored: ${state.staging.reason}`
      : "The rewind completed, but attachments could not be restored. Retry to restore them.";
  }
  if (state.droppedCount > 0) {
    const noun = state.droppedCount === 1 ? "1 attachment" : `${state.droppedCount} attachments`;
    const missing = state.droppedLabels?.length
      ? ` (${state.droppedLabels.join(", ")})`
      : "";
    return `The rewind completed, but ${noun} could not be restored${missing} because the original folder or attachment is no longer available. Continue without ${state.droppedCount === 1 ? "it" : "them"}.`;
  }
  return "The rewind completed, but restoration was incomplete.";
}

function reuseRestoredIds(
  prior: readonly ComposerPendingAttachment[],
  next: ComposerPendingAttachment[],
): ComposerPendingAttachment[] {
  if (prior.length === 0) return next;
  const used = new Set<string>();
  return next.map((item) => {
    const match = prior.find(
      (existing) => !used.has(existing.id) && sameComposerAttachment(existing, item),
    );
    if (!match) return item;
    used.add(match.id);
    return { ...item, id: match.id };
  });
}

/** Authoritative user prose from a rewind response; never falls back to raw fenced content for structured asks. */
function projectRestoredPrompt(
  result: RewindSessionResponse,
  fallbackText: string,
): string | null {
  if (result.restored_prompt !== undefined) return result.restored_prompt;
  if (
    (result.restored_content_parts?.length ?? 0) > 0 ||
    (result.restored_artifact_ids?.length ?? 0) > 0
  ) {
    try {
      return projectUserMessageParts("", result.restored_content_parts).prose;
    } catch {
      return null;
    }
  }
  return fallbackText;
}

/** Finish local transcript and composer restoration for an already-committed rewind. Never throws. */
export async function completeCommittedRewind(
  deps: RunRewindDeps,
  prior: RewindRestorationState,
): Promise<RewindRestorationState> {
  if (deps.shouldApply && !deps.shouldApply()) return prior;
  const { destination, response, fallbackText, preRewindDraft, preRewindAttachmentIds } = prior;
  let restoredPrompt = prior.restoredPrompt;
  let transcriptRefreshed = prior.transcriptRefreshed;
  let draftRestored = prior.draftRestored;
  let attachmentsCleared = prior.attachmentsCleared;
  let userEditedDuringRestore = prior.userEditedDuringRestore;

  if (restoredPrompt === null) {
    restoredPrompt = projectRestoredPrompt(response, fallbackText);
  }

  if (!transcriptRefreshed) {
    try {
      const transcript = await deps.client.listSessionMessages(destination.sessionId);
      if (deps.shouldApply && !deps.shouldApply()) return prior;
      await applySessionTranscriptSnapshot(
        deps.appStore,
        deps.client,
        destination.sessionId,
        deps.projectDir,
        transcript,
        deps.projects,
      );
      transcriptRefreshed = true;
    } catch {
      transcriptRefreshed = false;
    }
    // The removed turn takes its outcome with it. Without this read the notice
    // stays until the chat is read again.
    await refreshSessionSnapshot(deps.appStore, deps.client, destination.sessionId).catch(() => undefined);
  }

  if (deps.shouldApply && !deps.shouldApply()) return prior;
  if (!draftRestored && restoredPrompt !== null) {
    const currentDraft = composerDraftForSession(destination.sessionId);
    // Preserve newer text typed while rewind or transcript refresh was in flight.
    if (currentDraft !== preRewindDraft) {
      userEditedDuringRestore = true;
      draftRestored = true;
    } else {
      try {
        await replaceComposerDocumentDraft(destination, restoredPrompt);
        draftRestored = true;
      } catch {
        draftRestored = false;
      }
    }
  }

  // Check actual attachment ownership at mutation time (after replaceComposerDocumentDraft
  // resolves), excluding both pre-rewind chips and chips already restored by this rewind.
  if (!attachmentsCleared) {
    try {
      const preIds = new Set(preRewindAttachmentIds);
      const ownedIds = new Set([
        ...preRewindAttachmentIds,
        ...prior.pending.map((item) => item.id),
      ]);
      const current = pendingAttachmentsForSession(destination.sessionId);
      const hasUserAddedAttachments = current.some((item) => !ownedIds.has(item.id));
      if (hasUserAddedAttachments) {
        userEditedDuringRestore = true;
        for (const item of current) {
          if (preIds.has(item.id)) {
            await removeComposerDocumentAttachment(destination, item.id);
          }
        }
        attachmentsCleared = !pendingAttachmentsForSession(destination.sessionId)
          .some((item) => preIds.has(item.id));
      } else {
        const cleared = await clearComposerDocumentAttachments(destination);
        attachmentsCleared =
          cleared && pendingAttachmentsForSession(destination.sessionId).length === 0;
      }
    } catch {
      attachmentsCleared = false;
    }
  }

  let pending = prior.pending;
  let droppedCount = prior.droppedCount;
  let droppedLabels = prior.droppedLabels ?? [];
  let rebuilt = prior.rebuilt;
  if (!rebuilt || droppedCount > 0) {
    try {
      const project = deps.projects.find((p) => p.id === destination.projectId);
      const parsed = restorePendingAttachments({
        projectId: destination.projectId,
        sessionId: destination.sessionId,
        project,
        contentParts: response.restored_content_parts,
        artifactIds: response.restored_artifact_ids,
      });
      pending = reuseRestoredIds(prior.pending, parsed.pending);
      droppedCount = parsed.droppedCount;
      droppedLabels = parsed.droppedLabels;
      rebuilt = true;
    } catch {
      rebuilt = false;
    }
  }

  let staging: RewindStagingState = prior.staging;
  if (!attachmentsCleared) {
    staging = { ok: false, reason: "Prior attachments could not be cleared." };
  } else if (!rebuilt) {
    staging = { ok: false, reason: "Restored attachments could not be read." };
  } else if (pending.length === 0) {
    staging =
      userEditedDuringRestore || hasIntendedAttachmentSet(destination.sessionId, [])
        ? { ok: true }
        : { ok: false, reason: "Prior attachments could not be cleared." };
  } else {
    const live = pendingAttachmentsForSession(destination.sessionId);
    const alreadyStaged = pending.every((item) =>
      live.some((candidate) => candidate.id === item.id || sameComposerAttachment(candidate, item)),
    );
    if (alreadyStaged && staging.ok) {
      staging = { ok: true };
    } else {
      try {
        const stageResult = await stageComposerMutation(destination, pending);
        if (!stageResult.ok) {
          staging = { ok: false, reason: stageResult.reason };
        } else {
          const after = pendingAttachmentsForSession(destination.sessionId);
          const verified = pending.every((item) =>
            after.some((candidate) => candidate.id === item.id || sameComposerAttachment(candidate, item)),
          );
          staging = verified
            ? { ok: true }
            : { ok: false, reason: "Restored attachments could not be staged." };
        }
      } catch {
        staging = { ok: false, reason: "Could not stage content in that chat." };
      }
    }
  }

  return {
    response,
    destination,
    restoredPrompt,
    fallbackText,
    preRewindDraft,
    preRewindAttachmentIds,
    pending,
    rebuilt,
    droppedCount,
    droppedLabels,
    staging,
    transcriptRefreshed,
    draftRestored,
    attachmentsCleared,
    userEditedDuringRestore,
  };
}

/** Rewind on the host, then reload transcript and composer state. */
export async function runRewind(
  deps: RunRewindDeps,
  target: RecoveryTarget,
  planDigest: string,
): Promise<RewindRestorationState> {
  const destination = {
    projectId: deps.projectId,
    sessionId: deps.sessionId,
  };
  const preRewindDraft = composerDraftForSession(destination.sessionId);
  const preRewindAttachmentIds = pendingAttachmentsForSession(destination.sessionId)
    .map((attachment) => attachment.id);

  const result = await deps.client.rewindSession(deps.sessionId, {
    operation_id: target.operationId,
    message_id: target.messageId,
    mode: "before_turn",
    plan_digest: planDigest,
  });

  const initial: RewindRestorationState = {
    response: result,
    destination,
    restoredPrompt: projectRestoredPrompt(result, target.text),
    fallbackText: target.text,
    preRewindDraft,
    preRewindAttachmentIds,
    pending: [],
    rebuilt: false,
    droppedCount: 0,
    droppedLabels: [],
    staging: { ok: false, reason: "" },
    transcriptRefreshed: false,
    draftRestored: false,
    attachmentsCleared: false,
    userEditedDuringRestore: false,
  };
  if (deps.shouldApply && !deps.shouldApply()) return initial;

  // Pending sends cannot outlive transcript rewind.
  try {
    const lingering = deps.appStore.state.pendingSends[deps.sessionId];
    if (lingering?.length) {
      deps.appStore.actions.removePendingSends(
        deps.sessionId,
        lingering.map((entry) => entry.operationId),
      );
    }
  } catch {
    /* Post-commit cleanup failure must never bounce back to pre-commit preview. */
  }

  return completeCommittedRewind(deps, initial);
}
