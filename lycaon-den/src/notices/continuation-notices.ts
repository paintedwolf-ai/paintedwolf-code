import type { ActionContinuation, ContinuationNotice } from "../api/types.ts";
import { CLIENT_NOTICES } from "./client-notices.generated.ts";
import { publishSessionHostError, withdrawNotice } from "./notice-store.ts";

let hostBoot: { host: string; boot: string } | undefined;
const pending = new Map<string, { project: string; action: ActionContinuation }>();
const restarted = new Map<string, { project: string; action: ActionContinuation }>();

const current = new Map<string, { revision: number; id?: string; project: string }>();

export function applyContinuationNotice(project: string, notice: ContinuationNotice): void {
  if (notice.boot_id && hostBoot && notice.boot_id !== hostBoot.boot) return;
  const session = notice.session_id;
  clearRestartNotice(session);
  if ((current.get(session)?.revision ?? 0) >= notice.revision) return;
  current.set(session, { revision: notice.revision, id: notice.continuation_id, project });
  withdrawNotice("coordinator_not_continued", { kind: "session", projectId: project, sessionId: session });
  if (notice.host_error) {
    publishSessionHostError(notice.host_error, project, session);
  }
}

export function currentContinuationId(session: string): string | undefined {
  return current.get(session)?.id ?? restarted.get(session)?.action.continuation_id;
}

export function resetContinuationNotices(): void {
  for (const [sessionId, { project: projectId, id }] of current) {
    if (id) withdrawNotice("coordinator_not_continued", { kind: "session", projectId, sessionId });
  }
  current.clear();
}

export function applyActionContinuation(project: string, action: ActionContinuation): void {
  if (!hostBoot || action.boot_id !== hostBoot.boot) return;
  if (action.state === "pending") {
    pending.set(action.continuation_id, { project, action });
  } else {
    pending.delete(action.continuation_id);
    if (action.state === "continued") clearRestartNotice(action.session_id);
  }
}

export function noteContinuationHostBoot(host: string, boot?: string): void {
  if (hostBoot && hostBoot.host !== host) {
    pending.clear();
    for (const session of restarted.keys()) clearRestartNotice(session);
    hostBoot = undefined;
  }
  if (!boot || hostBoot?.boot === boot) return;
  if (hostBoot) {
    resetContinuationNotices();
    const now = new Date().toISOString();
    for (const { project, action } of pending.values()) {
      const result: ActionContinuation = {
        ...action, state: "not_continued", reason: "host_restarted", resolved_at: now,
      };
      restarted.set(action.session_id, { project, action: result });
      const { title, message } = CLIENT_NOTICES.continuation_host_restarted;
      publishSessionHostError({
        code: "coordinator_not_continued",
        title,
        message,
        actions: ["prompt_keep_going"],
      }, project, action.session_id);
    }
    pending.clear();
  }
  hostBoot = { host, boot };
}

function clearRestartNotice(sessionId: string): void {
  const expired = restarted.get(sessionId);
  if (!expired) return;
  restarted.delete(sessionId);
  withdrawNotice("coordinator_not_continued", { kind: "session", projectId: expired.project, sessionId });
}

export function restartedContinuation(sessionId: string): ActionContinuation | undefined {
  return restarted.get(sessionId)?.action;
}
