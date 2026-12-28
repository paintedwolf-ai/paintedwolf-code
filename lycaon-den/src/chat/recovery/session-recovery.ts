import type { LycaonClient } from "../../api/client.ts";
import type { Message, Project, RewindSessionResponse } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { ComposerPendingAttachment } from "../composer/composer-attachments.ts";
import { composerDraftForSession } from "../composer/composer-drafts.ts";
import {
  clearComposerDocumentAttachments,
  replaceComposerDocumentDraft,
  stageComposerMutation,
} from "../composer/composer-document-store.ts";
import { restorePendingAttachments } from "../transcript/content/restore-attachments.ts";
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
};

export type RewindStagingState =
  | { ok: true }
  | { ok: false; reason: string };

export type RewindRestorationState = {
  /** Authoritative response from the already-committed host rewind. */
  response: RewindSessionResponse;
  /** Destination captured when the rewind started. */
  destination: { projectId: string; sessionId: string };
  /** Prose-only prompt restored from the host (never raw fenced content). */
  restoredPrompt: string;
  /** Rebuilt pending attachments for the composer. */
  pending: ComposerPendingAttachment[];
  /** Number of attachment chips on the rewound ask that could not be rebuilt. */
  droppedCount: number;
  /** Outcome of local composer attachment staging. */
  staging: RewindStagingState;
  /** Whether transcript reload and hydration succeeded after host commit. */
  transcriptRefreshed: boolean;
  /** Whether the restored draft was applied to the composer. */
  draftRestored: boolean;
  /** Whether prior composer attachments were cleared before restaging. */
  attachmentsCleared: boolean;
};

export function isRewindRestorationComplete(
  state: RewindRestorationState,
): boolean {
  return (
    state.transcriptRefreshed &&
    state.draftRestored &&
    state.staging.ok &&
    state.droppedCount === 0
  );
}

/** Safe user-facing summary of an incomplete post-commit restoration. */
export function rewindIncompleteMessage(
  state: RewindRestorationState,
): string {
  if (!state.transcriptRefreshed) {
    return "The rewind completed, but the chat transcript could not be refreshed. Retry to finish restoring.";
  }
  if (!state.draftRestored) {
    return "The rewind completed, but the composer draft could not be restored. Retry to finish restoring.";
  }
  if (!state.staging.ok) {
    return state.staging.reason
      ? `The rewind completed, but attachments could not be restored: ${state.staging.reason}`
      : "The rewind completed, but attachments could not be restored. Retry to restore them.";
  }
  if (state.droppedCount > 0) {
    const noun = state.droppedCount === 1 ? "1 attachment" : `${state.droppedCount} attachments`;
    return `The rewind completed, but ${noun} could not be restored.`;
  }
  return "The rewind completed, but restoration was incomplete.";
}

/** Finish local transcript and composer restoration for an already-committed rewind. */
export async function completeCommittedRewind(
  deps: RunRewindDeps,
  prior: RewindRestorationState,
): Promise<RewindRestorationState> {
  const { destination, response, restoredPrompt } = prior;
  let transcriptRefreshed = prior.transcriptRefreshed;
  let draftRestored = prior.draftRestored;
  let attachmentsCleared = prior.attachmentsCleared;

  if (!transcriptRefreshed) {
    try {
      const transcript = await deps.client.listSessionMessages(destination.sessionId);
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
  }

  if (!draftRestored) {
    const existingDraft = composerDraftForSession(destination.sessionId);
    // Preserve newer text typed after the host commit.
    if (existingDraft && existingDraft !== restoredPrompt && prior.attachmentsCleared) {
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

  if (!attachmentsCleared) {
    try {
      await clearComposerDocumentAttachments(destination);
      attachmentsCleared = true;
    } catch {
      attachmentsCleared = false;
    }
  }

  const project = deps.projects.find((p) => p.id === destination.projectId);
  const rebuilt = restorePendingAttachments({
    projectId: destination.projectId,
    sessionId: destination.sessionId,
    project,
    contentParts: response.restored_content_parts,
    artifactIds: response.restored_artifact_ids,
  });

  let staging: RewindStagingState = prior.staging;
  if (rebuilt.pending.length === 0) {
    staging = { ok: true };
  } else if (!staging.ok || !prior.attachmentsCleared) {
    const stageResult = await stageComposerMutation(destination, rebuilt.pending);
    staging = stageResult.ok
      ? { ok: true }
      : { ok: false, reason: stageResult.reason };
  }

  return {
    response,
    destination,
    restoredPrompt,
    pending: rebuilt.pending,
    droppedCount: rebuilt.droppedCount,
    staging,
    transcriptRefreshed,
    draftRestored,
    attachmentsCleared,
  };
}

/** Rewind on the host, then reload transcript and composer state. */
export async function runRewind(
  deps: RunRewindDeps,
  target: RecoveryTarget,
  planDigest: string,
): Promise<RewindRestorationState> {
  const result = await deps.client.rewindSession(deps.sessionId, {
    operation_id: target.operationId,
    message_id: target.messageId,
    mode: "before_turn",
    plan_digest: planDigest,
  });

  // Pending sends cannot outlive transcript rewind.
  const lingering = deps.appStore.state.pendingSends[deps.sessionId];
  if (lingering?.length) {
    deps.appStore.actions.removePendingSends(
      deps.sessionId,
      lingering.map((entry) => entry.operationId),
    );
  }

  const destination = {
    projectId: deps.projectId,
    sessionId: deps.sessionId,
  };
  const restoredPrompt = result.restored_prompt ?? target.text;
  return completeCommittedRewind(deps, {
    response: result,
    destination,
    restoredPrompt,
    pending: [],
    droppedCount: 0,
    staging: { ok: false, reason: "" },
    transcriptRefreshed: false,
    draftRestored: false,
    attachmentsCleared: false,
  });
}
