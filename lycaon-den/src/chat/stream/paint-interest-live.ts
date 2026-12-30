import { createEffect, createMemo, createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { hasPromptInFlight } from "../session/session-activity.ts";
import {
  followSessionLiveStream,
  streamingMessageId,
  type PaintedLiveTarget,
} from "./session-live-stream.ts";
import { SESSION_STATUS } from "../../api/vocab.generated.ts";

export type PaintInterestOpts = {
  appStore: AppStore;
  client: () => LycaonClient | null;
  sessionId?: () => string | undefined;
  /** Paint-only subscriptions sleep with their resident surface. */
  active?: () => boolean;
  /** Child session of the worker whose Activity is painted. */
  paintedWorkerSession?: () => string | null | undefined;
  /** Skip subscribe while chat hydrate holds the lock. */
  hydrationLock?: () => string | undefined | null;
};

/** Subscribe to session streams for painted live drafts only. */
export function bindPaintInterestLiveStreams(opts: PaintInterestOpts): void {
  const targets = createMemo(
    () => paintedLiveTargets(opts),
    { equals: samePaintedLiveTargets },
  );
  const [reconnectAttempt, setReconnectAttempt] = createSignal(0);

  createEffect(() => {
    const client = opts.client();
    if (!client) return;
    const currentTargets = targets();
    const attempt = reconnectAttempt();
    if (currentTargets.length) return { client, targets: currentTargets, attempt };
  }, request => untrack(() => {
    if (!request) return;
    const ac = new AbortController();
    let retryTimer: ReturnType<typeof setTimeout> | undefined;
    const scheduleRetry = () => {
      if (ac.signal.aborted || retryTimer !== undefined) return;
      const delayMs = Math.min(2_000, 100 * 2 ** Math.min(request.attempt, 4));
      retryTimer = setTimeout(() => {
        retryTimer = undefined;
        if (!ac.signal.aborted) setReconnectAttempt((n) => n + 1);
      }, delayMs);
    };
    for (const target of request.targets) {
      void followSessionLiveStream({
        client: request.client,
        appStore: opts.appStore,
        target,
        signal: ac.signal,
      }).catch(() => scheduleRetry());
    }
    return () => {
      if (retryTimer !== undefined) clearTimeout(retryTimer);
      ac.abort();
    };
  }, false));
}

function paintedLiveTargets(opts: PaintInterestOpts): PaintedLiveTarget[] {
  if (opts.active?.() === false) return [];
  if (opts.hydrationLock?.()?.trim()) return [];
  const targets: PaintedLiveTarget[] = [];
  const parentSessionId = opts.sessionId?.()?.trim();
  if (parentSessionId) {
    const busy =
      opts.appStore.state.currentSession?.id === parentSessionId &&
      (opts.appStore.state.currentSession.status === SESSION_STATUS.BUSY ||
        opts.appStore.state.sessionActivity[parentSessionId]?.llmTurn?.status ===
          "active" ||
        hasPromptInFlight(opts.appStore.state.sessionActivity[parentSessionId]));
    if (busy) {
      const messageId = streamingMessageId(opts.appStore.state.messages);
      if (messageId) {
        targets.push({
          sessionId: parentSessionId,
          messageId,
          kind: "parent",
        });
      }
    }
  }

  const childSessionId = opts.paintedWorkerSession?.()?.trim();
  if (childSessionId) {
    const rows = opts.appStore.state.workerTranscripts[childSessionId]?.rows;
    const messageId = streamingMessageId(rows);
    if (messageId) {
      targets.push({
        sessionId: childSessionId,
        messageId,
        kind: "worker",
      });
    }
  }
  return targets;
}

function samePaintedLiveTargets(
  left: readonly PaintedLiveTarget[],
  right: readonly PaintedLiveTarget[],
): boolean {
  return (
    left.length === right.length &&
    left.every((target, index) => {
      const other = right[index];
      return (
        other !== undefined &&
        target.sessionId === other.sessionId &&
        target.messageId === other.messageId &&
        target.kind === other.kind
      );
    })
  );
}
