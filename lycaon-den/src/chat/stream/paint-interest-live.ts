import { createEffect, createMemo, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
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

const PERMANENT_STREAM_STATUSES = new Set([403, 404, 410]);

function isPermanentStreamError(error: unknown): boolean {
  if (error instanceof LycaonApiError) {
    return error.status !== undefined && PERMANENT_STREAM_STATUSES.has(error.status);
  }
  if (error instanceof BackendTransportError) {
    if (error.responseStatus !== undefined && PERMANENT_STREAM_STATUSES.has(error.responseStatus)) {
      return true;
    }
    return isPermanentStreamError(error.cause);
  }
  return false;
}

/** Subscribe to session streams for painted live drafts only. */
export function bindPaintInterestLiveStreams(opts: PaintInterestOpts): void {
  const targets = createMemo(
    () => paintedLiveTargets(opts),
    { equals: samePaintedLiveTargets },
  );

  createEffect(() => {
    const client = opts.client();
    if (!client) return;
    const currentTargets = targets();
    if (currentTargets.length) return { client, targets: currentTargets };
  }, request => untrack(() => {
    if (!request) return;
    const ac = new AbortController();
    const timers = new Set<ReturnType<typeof setTimeout>>();

    const startTarget = (target: PaintedLiveTarget) => {
      let attempt = 0;
      const run = () => {
        if (ac.signal.aborted) return;
        void followSessionLiveStream({
          client: request.client,
          appStore: opts.appStore,
          target,
          signal: ac.signal,
          onReceive: () => {
            attempt = 0;
          },
        }).catch((error: unknown) => {
          if (ac.signal.aborted || isPermanentStreamError(error)) return;
          const delayMs = Math.min(2_000, 100 * 2 ** Math.min(attempt, 4));
          attempt += 1;
          const timer = setTimeout(() => {
            timers.delete(timer);
            run();
          }, delayMs);
          timers.add(timer);
        });
      };
      run();
    };

    for (const target of request.targets) {
      startTarget(target);
    }
    return () => {
      for (const timer of timers) clearTimeout(timer);
      timers.clear();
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
