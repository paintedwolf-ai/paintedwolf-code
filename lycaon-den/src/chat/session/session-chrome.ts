import { applyCachedSessionMode } from "./session-chat-cache.ts";
import type { LycaonClient } from "../../api/client.ts";
import { refreshFindings } from "../actions/findings-actions.ts";
import { refreshQueue } from "../actions/queue-actions.ts";
import { refreshProgress } from "../progress/progress-actions.ts";
import { refreshCoordinatorContext } from "../workflow/coordinator-context-actions.ts";
import {
  applyBackgroundProcessOutputs,
  refreshBackgroundProcessSnapshots,
} from "../tool/background-process-store.ts";
import {
  applyPreviewAttachment,
  refreshLivePreviewSnapshots,
} from "../visual/preview-store.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { Session, SessionBootstrap } from "../../api/types.ts";
import {
  noticeReporterFor,
  resumeProjectEventsAfter,
} from "../../platform/connection/app-connection.ts";
import { sessionScope } from "../../notices/notice-scope.ts";
import type { ContinuationSnapshotFetch } from "../../notices/continuation-notices.ts";

type SessionChromeHydration = {
  epoch: number;
  hydrated: boolean;
  inflight: Promise<void> | null;
};

let hydrationByStore = new WeakMap<AppStore, Map<string, SessionChromeHydration>>();
export const SESSION_CHROME_HYDRATION_CAP = 128;

function trimHydrations(sessions: Map<string, SessionChromeHydration>): void {
  while (sessions.size > SESSION_CHROME_HYDRATION_CAP) {
    const oldest = sessions.keys().next().value;
    if (oldest === undefined) return;
    sessions.delete(oldest);
  }
}

function hydrationForEpoch(
  appStore: AppStore,
  sessionId: string,
  epoch: number,
): SessionChromeHydration {
  let sessions = hydrationByStore.get(appStore);
  if (!sessions) {
    sessions = new Map();
    hydrationByStore.set(appStore, sessions);
  }
  let hydration = sessions.get(sessionId);
  if (!hydration || hydration.epoch !== epoch) {
    hydration = { epoch, hydrated: false, inflight: null };
  }
  sessions.delete(sessionId);
  sessions.set(sessionId, hydration);
  trimHydrations(sessions);
  return hydration;
}

function hydrationFor(appStore: AppStore, sessionId: string): SessionChromeHydration {
  return hydrationForEpoch(appStore, sessionId, appStore.state.sessionViewEpoch);
}

function reportAuxiliaryChromeError(session: Session, err: unknown): void {
  noticeReporterFor(sessionScope(session.project_id, session.id)).reportError(err);
}

const latestReplayTokenByStore = new WeakMap<AppStore, Map<string, number>>();
let bootstrapInstallSerial = 0;

function latestReplayTokensFor(appStore: AppStore): Map<string, number> {
  let tokens = latestReplayTokenByStore.get(appStore);
  if (!tokens) {
    tokens = new Map();
    latestReplayTokenByStore.set(appStore, tokens);
  }
  return tokens;
}

/** Install store-backed bootstrap slices and return the resulting view epoch. */
export function installSessionBootstrapChrome(
  appStore: AppStore,
  bootstrap: SessionBootstrap,
  session = bootstrap.session,
  continuationFetch?: ContinuationSnapshotFetch,
): number {
  hydrationForEpoch(appStore, session.id, appStore.state.sessionViewEpoch + 1).hydrated = true;
  applyCachedSessionMode(session.id, session);
  appStore.actions.installSessionBootstrap(bootstrap, session, continuationFetch);
  hydrationFor(appStore, session.id).hydrated = true;
  return appStore.state.sessionViewEpoch;
}

/**
 * Installs a bootstrap snapshot, runs `hydrate`, and guarantees cursor replay
 * on every exit unless a later-installed bootstrap for the same chat has
 * already replayed from its own cursor.
 */
export async function applySessionBootstrapWithReplay<T>(
  appStore: AppStore,
  bootstrap: SessionBootstrap,
  opts: {
    session?: Session;
    continuationFetch?: ContinuationSnapshotFetch;
    resumeEvents?: boolean;
    resumeAfter?: (cursor: string) => void;
    hydrate: (epoch: number) => Promise<T>;
  },
): Promise<T> {
  const installToken = ++bootstrapInstallSerial;
  const session = opts.session ?? bootstrap.session;
  const sessionKey = session.id.trim();
  let epoch: number;
  try {
    epoch = installSessionBootstrapChrome(
      appStore,
      bootstrap,
      session,
      opts.continuationFetch,
    );
  } finally {
    opts.continuationFetch?.finish();
  }
  try {
    return await opts.hydrate(epoch);
  } finally {
    const tokens = latestReplayTokensFor(appStore);
    if (
      opts.resumeEvents !== false &&
      bootstrap.event_cursor &&
      (tokens.get(sessionKey) ?? 0) < installToken
    ) {
      tokens.set(sessionKey, installToken);
      (opts.resumeAfter ?? resumeProjectEventsAfter)(bootstrap.event_cursor);
    }
  }
}

/** Apply auxiliary process and preview mirrors without blocking transcript hydration. */
export function applySessionBootstrapAuxiliaryChrome(
  appStore: AppStore,
  bootstrap: SessionBootstrap,
  session = bootstrap.session,
): void {
  let ok = true;
  try {
    applyBackgroundProcessOutputs(
      bootstrap.session.id,
      bootstrap.background_outputs,
    );
  } catch (err) {
    ok = false;
    reportAuxiliaryChromeError(session, err);
  }
  try {
    for (const preview of bootstrap.previews ?? []) {
      applyPreviewAttachment(preview);
    }
  } catch (err) {
    ok = false;
    reportAuxiliaryChromeError(session, err);
  }
  hydrationFor(appStore, session.id).hydrated = ok;
}

/** Hydrates session views once per epoch. */
export function ensureSessionChrome(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
): Promise<void> {
  const sid = sessionId.trim();
  if (!sid) return Promise.resolve();
  const hydration = hydrationFor(appStore, sid);
  if (hydration.hydrated) return Promise.resolve();
  if (hydration.inflight) return hydration.inflight;
  const settled = (refresh: Promise<unknown>) => refresh.then(() => true, () => false);
  hydration.inflight = Promise.all([
    settled(refreshProgress(appStore, client, sid)),
    settled(refreshFindings(appStore, client, sid)),
    settled(refreshQueue(appStore, client, sid)),
    settled(refreshCoordinatorContext(appStore, client, sid)),
    settled(refreshBackgroundProcessSnapshots(client, sid)),
    settled(refreshLivePreviewSnapshots(client, sid)),
  ]).then((results) => {
    hydration.hydrated = results.every(Boolean);
    hydration.inflight = null;
  });
  return hydration.inflight;
}

export function resetSessionChromeHydrationForTests(): void {
  hydrationByStore = new WeakMap();
}
