import { invalidateWatchRead, readWatchSnapshot, type WatchSnapshotState } from "./watch-snapshot.ts";
import { applyRun, isEndedRunStatus, reconcileRuns } from "./watch-runs.ts";
import { createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type {
  AgentWatch,
  AgentWatchListResponse,
  AgentWatchReceipt,
  ProjectWatch,
  ProjectWatchListResponse,
  StandingWatch,
  WatchEvent,
  WatchRun,
  WatchRunEvent,
} from "../api/types.ts";
import { persistAppStateInBackground } from "../store/app-state-background-write.ts";
import {
  appStateUnwritten,
  flushAppState,
  getAppStateSnapshot,
} from "../store/app-state-snapshot.ts";

export function needsPauseNotice(w: StandingWatch): boolean {
  return w.state === "paused" && (
    w.state_reason === "consecutive_failures" ||
    w.state_reason === "target_unavailable" ||
    w.state_reason === "source_unavailable"
  );
}

type ProjectWatchesView = {
  readonly projectId: string;
  readonly hydrated: boolean;
  readonly loading: boolean;
  readonly error: string | null;
  readonly standingWatches: readonly StandingWatch[];
  readonly standingById: ReadonlyMap<string, StandingWatch>;
  readonly liveAgentWatches: readonly AgentWatch[];
  readonly queuedRuns: readonly WatchRun[];
  readonly activeRunBySession: ReadonlyMap<
    string,
    { watch: StandingWatch; run: WatchRun }
  >;
  readonly recentlyEndedRuns: readonly WatchRun[];
  readonly hasUnpricedStandingWatch: boolean;
  readonly needsAttention: boolean;
};

type SessionWatchesView = {
  readonly sessionId: string;
  readonly hydrated: boolean;
  readonly loading: boolean;
  readonly error: string | null;
  readonly watches: readonly AgentWatch[];
  readonly byHandle: ReadonlyMap<string, AgentWatch>;
  readonly proposals: readonly AgentWatch[];
  readonly receiptsByHandle: ReadonlyMap<string, AgentWatchReceipt>;
};

type ProjectState = WatchSnapshotState & {
  deleted: Set<string>;
  standing: Map<string, StandingWatch>;
  agent: Map<string, AgentWatch>;
  revisions: Map<string, number>;
  hasUnpriced: boolean;
};

type SessionState = WatchSnapshotState & {
  watches: Map<string, AgentWatch>;
  receipts: Map<string, AgentWatchReceipt>;
  revisions: Map<string, number>;
};

const ENDED_WINDOW_MS = 24 * 3_600_000;
const projectStates = new Map<string, ProjectState>();
const sessionStates = new Map<string, SessionState>();

// Host events and preference writes can follow each other in one JavaScript turn.
// The signal tracks view publication while the owner supplies its current value.
function createWatchView<T>(initial: T) {
  let current = initial;
  const [revision, bumpRevision] = createSignal(0);
  return [
    () => {
      void revision();
      return current;
    },
    (next: T) => {
      if (Object.is(current, next)) return;
      current = next;
      bumpRevision((previous) => previous + 1);
    },
  ] as const;
}

const [publishedProjects, setPublishedProjects] =
  createWatchView<ReadonlyMap<string, ProjectWatchesView>>(new Map());
const [publishedSessions, setPublishedSessions] =
  createWatchView<ReadonlyMap<string, SessionWatchesView>>(new Map());
const [hiddenOverflows, setHiddenOverflows] = createWatchView<Readonly<Record<string, string>>>(
  getAppStateSnapshot().hiddenProposalOverflows ?? {},
);

function getProjectState(projectId: string): ProjectState {
  let s = projectStates.get(projectId);
  if (!s) {
    s = {
      standing: new Map(),
      deleted: new Set(),
      agent: new Map(),
      revisions: new Map(),
      hasUnpriced: false,
      hydrated: false,
      loading: false,
      error: null,
    };
    projectStates.set(projectId, s);
  }
  return s;
}

function getSessionState(sessionId: string): SessionState {
  let s = sessionStates.get(sessionId);
  if (!s) {
    s = {
      watches: new Map(),
      receipts: new Map(),
      revisions: new Map(),
      hydrated: false,
      loading: false,
      error: null,
    };
    sessionStates.set(sessionId, s);
  }
  return s;
}

function buildProjectView(
  projectId: string,
  s: ProjectState,
): ProjectWatchesView {
  const allStanding = [...s.standing.values()].sort((a, b) => {
    const byCreated = a.created_at.localeCompare(b.created_at);
    return byCreated !== 0 ? byCreated : a.watch_id.localeCompare(b.watch_id);
  });
  const standingWatches = allStanding.filter((w) => w.state !== "completed");
  const standingById = new Map(allStanding.map((w) => [w.watch_id, w]));
  const liveAgentWatches = [...s.agent.values()]
    .filter((w) => w.state === "live")
    .sort((a, b) => {
      const c = a.created_at.localeCompare(b.created_at);
      return c !== 0 ? c : a.handle.localeCompare(b.handle);
    });

  const queuedRuns: WatchRun[] = [];
  const activeRunBySession = new Map<
    string,
    { watch: StandingWatch; run: WatchRun }
  >();
  const endedRuns: WatchRun[] = [];
  const cutoffMs = Date.now() - ENDED_WINDOW_MS;

  for (const sw of allStanding) {
    const seenRunIds = new Set<string>();
    const runs = [
      ...(sw.active_run ? [sw.active_run] : []),
      ...(sw.recent_runs ?? []),
    ];
    for (const run of runs) {
      if (seenRunIds.has(run.run_id)) continue;
      seenRunIds.add(run.run_id);
      if (run.status === "queued") {
        queuedRuns.push(run);
      } else if (
        (run.status === "running" || run.status === "waiting_for_owner") &&
        run.session_id
      ) {
        activeRunBySession.set(run.session_id, { watch: sw, run });
      } else if (isEndedRunStatus(run.status) && run.ended_at) {
        const endedMs = Date.parse(run.ended_at);
        if (Number.isNaN(endedMs) || endedMs >= cutoffMs) {
          endedRuns.push(run);
        }
      }
    }
  }

  queuedRuns.sort((a, b) => a.scheduled_at.localeCompare(b.scheduled_at));
  endedRuns.sort((a, b) =>
    (b.ended_at ?? b.created_at).localeCompare(a.ended_at ?? a.created_at),
  );

  const needsAttention = standingWatches.some(
    (w) =>
      w.state === "disabled" ||
      needsPauseNotice(w) ||
      w.active_run?.status === "waiting_for_owner",
  );

  return {
    projectId,
    hydrated: s.hydrated,
    loading: s.loading,
    error: s.error,
    standingWatches,
    standingById,
    liveAgentWatches,
    queuedRuns,
    activeRunBySession,
    recentlyEndedRuns: endedRuns,
    hasUnpricedStandingWatch: s.hasUnpriced,
    needsAttention,
  };
}

function buildSessionView(
  sessionId: string,
  s: SessionState,
): SessionWatchesView {
  const watches = [...s.watches.values()].sort((a, b) => {
    const c = a.created_at.localeCompare(b.created_at);
    return c !== 0 ? c : a.handle.localeCompare(b.handle);
  });
  const byHandle = new Map(watches.map((w) => [w.handle, w]));
  const proposals = watches.filter(
    (w) => w.state === "live" && w.standing_draft != null,
  );
  return {
    sessionId,
    hydrated: s.hydrated,
    loading: s.loading,
    error: s.error,
    watches,
    byHandle,
    proposals,
    receiptsByHandle: new Map(s.receipts),
  };
}

function publishProjectWatches(projectId: string): void {
  const cur = projectStates.get(projectId);
  const view = cur ? buildProjectView(projectId, cur) : undefined;
  const next = new Map(untrack(publishedProjects));
  if (view) next.set(projectId, view);
  else next.delete(projectId);
  setPublishedProjects(next);
}

function publishSessionWatches(sessionId: string): void {
  const cur = sessionStates.get(sessionId);
  const view = cur ? buildSessionView(sessionId, cur) : undefined;
  const next = new Map(untrack(publishedSessions));
  if (view) next.set(sessionId, view);
  else next.delete(sessionId);
  setPublishedSessions(next);
}

const EMPTY_PROJECT_VIEW = (projectId: string): ProjectWatchesView => ({
  projectId,
  hydrated: false,
  loading: false,
  error: null,
  standingWatches: [],
  standingById: new Map(),
  liveAgentWatches: [],
  queuedRuns: [],
  activeRunBySession: new Map(),
  recentlyEndedRuns: [],
  hasUnpricedStandingWatch: false,
  needsAttention: false,
});

const EMPTY_SESSION_VIEW = (sessionId: string): SessionWatchesView => ({
  sessionId,
  hydrated: false,
  loading: false,
  error: null,
  watches: [],
  byHandle: new Map(),
  proposals: [],
  receiptsByHandle: new Map(),
});

export function projectWatchesFor(projectId: string): ProjectWatchesView {
  const id = projectId.trim();
  if (!id) return EMPTY_PROJECT_VIEW("");
  return publishedProjects().get(id) ?? EMPTY_PROJECT_VIEW(id);
}

export function allPublishedProjectWatches(): ReadonlyMap<
  string,
  ProjectWatchesView
> {
  return publishedProjects();
}

export function standingWatchNeedsAttentionFor(projectId: string): boolean {
  return projectWatchesFor(projectId).needsAttention;
}

export function sessionWatchesFor(sessionId: string): SessionWatchesView {
  const id = sessionId.trim();
  if (!id) return EMPTY_SESSION_VIEW("");
  return publishedSessions().get(id) ?? EMPTY_SESSION_VIEW(id);
}

function applyProjectWatchesSnapshot(s: ProjectState, snap: ProjectWatchListResponse, changed: ReadonlySet<string>) {
  const standing = new Map<string, StandingWatch>();
  const agent = new Map<string, AgentWatch>();
  for (const id of changed) {
    const sw = s.standing.get(id);
    if (sw) standing.set(id, sw);
    const live = s.agent.get(id);
    if (live) agent.set(id, live);
  }
  for (const item of snap.watches) {
    const id = item.watch_id;
    if (s.deleted.has(id) || changed.has(id)) continue;
    const previous = s.standing.get(id);
    if (item.standing_watch && item.owner_kind === "person") {
      const incoming = item.standing_watch;
      const next = previous && incoming.revision < previous.revision
        ? previous : reconcileRuns(previous, incoming, true);
      standing.set(id, next);
      s.revisions.set(id, next.revision);
    } else if (item.agent_watch) {
      const watch = upsertSessionWatchInternal(item.agent_watch);
      if (!watch || watch.state !== "live") continue;
      agent.set(id, watch);
      s.revisions.set(id, watch.revision);
    }
  }
  s.standing = standing;
  s.agent = agent;
  s.hasUnpriced = changed.size ? [...standing.values()].some(w => w.state === "enabled" && w.allow_unpriced)
    : snap.has_unpriced_standing_watch;
}

function reconcileAgent(s: SessionState, watch: AgentWatch, receipt?: AgentWatchReceipt) {
  const previous = s.watches.get(watch.handle);
  if (previous && (watch.revision < previous.revision ||
    (previous.state === "terminal" && watch.state !== "terminal"))) return previous;
  if (watch.revision < (s.revisions.get(watch.watch_id) ?? 0)) return;
  s.revisions.set(watch.watch_id, watch.revision);
  const final = receipt ?? watch.final_receipt;
  if (final) s.receipts.set(watch.handle, final);
  return watch;
}

function upsertSessionWatchInternal(watch: AgentWatch, receipt?: AgentWatchReceipt) {
  const sid = watch.session_id.trim();
  if (!sid) return;
  const s = getSessionState(sid);
  const accepted = reconcileAgent(s, watch, receipt);
  if (accepted) {
    s.watches.set(watch.handle, accepted);
    publishSessionWatches(sid);
  }
  return accepted;
}

function applySessionWatchesSnapshot(s: SessionState, snap: AgentWatchListResponse, changed: ReadonlySet<string>) {
  const watches = new Map<string, AgentWatch>();
  for (const watch of s.watches.values()) {
    if (changed.has(watch.watch_id)) watches.set(watch.handle, watch);
  }
  for (const watch of snap.watches) {
    if (changed.has(watch.watch_id)) continue;
    const accepted = reconcileAgent(s, watch);
    if (accepted) watches.set(watch.handle, accepted);
  }
  s.watches = watches;
}

export function upsertStandingWatchInStore(sw: StandingWatch): void {
  const pid = sw.project_id.trim();
  if (!pid) return;
  const s = getProjectState(pid);
  const prevRev = s.revisions.get(sw.watch_id) ?? 0;
  if (s.deleted.has(sw.watch_id) || sw.revision < prevRev) return;
  invalidateWatchRead(s, sw.watch_id);
  s.revisions.set(sw.watch_id, sw.revision);
  s.standing.set(sw.watch_id, reconcileRuns(s.standing.get(sw.watch_id), sw, false));
  s.hasUnpriced = [...s.standing.values()].some(
    (w) => w.state === "enabled" && w.allow_unpriced,
  );
  publishProjectWatches(pid);
}

export function removeStandingWatchFromStore(
  projectId: string,
  watchId: string,
): void {
  const pid = projectId.trim();
  if (!pid) return;
  const s = projectStates.get(pid);
  if (!s) return;
  invalidateWatchRead(s, watchId);
  s.deleted.add(watchId);
  s.standing.delete(watchId);
  s.hasUnpriced = [...s.standing.values()].some(
    (w) => w.state === "enabled" && w.allow_unpriced,
  );
  publishProjectWatches(pid);
}

export function upsertAgentWatchInStore(
  watch: AgentWatch,
  receipt?: AgentWatchReceipt,
): void {
  const accepted = upsertSessionWatchInternal(watch, receipt);
  if (!accepted || accepted !== watch) return;
  invalidateWatchRead(getSessionState(watch.session_id), watch.watch_id);
  const pid = watch.project_id.trim();
  if (pid && projectStates.has(pid)) {
    const ps = getProjectState(pid);
    if ((ps.revisions.get(watch.watch_id) ?? 0) > watch.revision) return;
    invalidateWatchRead(ps, watch.watch_id);
    ps.revisions.set(watch.watch_id, watch.revision);
    if (watch.state === "live") ps.agent.set(watch.watch_id, watch);
    else ps.agent.delete(watch.watch_id);
    publishProjectWatches(pid);
  }
}

export async function refreshProjectWatches(
  client: LycaonClient | null,
  projectId: string,
): Promise<void> {
  const pid = projectId.trim();
  if (!client || !pid) return;
  const s = getProjectState(pid);
  return readWatchSnapshot(s, () => projectStates.get(pid) === s,
    () => client.listProjectWatches(pid, { owner: "all" }),
    (snapshot, changed) => applyProjectWatchesSnapshot(s, snapshot, changed), () => publishProjectWatches(pid));
}

export function ensureProjectWatchesHydrated(
  client: LycaonClient | null,
  projectId: string,
): void {
  const pid = projectId.trim();
  if (!client || !pid) return;
  const s = getProjectState(pid);
  if (s.hydrated || s.loading || s.error !== null) return;
  void refreshProjectWatches(client, pid);
}

export async function refreshSessionWatches(
  client: LycaonClient | null,
  sessionId: string,
): Promise<void> {
  const sid = sessionId.trim();
  if (!client || !sid) return;
  const s = getSessionState(sid);
  return readWatchSnapshot(s, () => sessionStates.get(sid) === s,
    () => client.listWatches(sid),
    (snapshot, changed) => applySessionWatchesSnapshot(s, snapshot, changed), () => publishSessionWatches(sid));
}

export function ensureSessionWatchesHydrated(
  client: LycaonClient | null,
  sessionId: string,
): void {
  const sid = sessionId.trim();
  if (!client || !sid) return;
  const s = getSessionState(sid);
  if (s.hydrated || s.loading || s.error !== null) return;
  void refreshSessionWatches(client, sid);
}

function applyProjectedWatch(pw: ProjectWatch): void {
  if (pw.standing_watch) {
    upsertStandingWatchInStore(pw.standing_watch);
  } else if (pw.agent_watch) {
    upsertAgentWatchInStore(pw.agent_watch);
  }
}

export function applyWatchUpdatedEvent(
  ev: WatchEvent,
  client?: LycaonClient | null,
): void {
  const pid = ev.project_id.trim();
  const project = projectStates.get(pid);
  const session = ev.session_id && sessionStates.get(ev.session_id);
  if (ev.action === "deleted" && ev.owner_kind === "person") {
    removeStandingWatchFromStore(pid, ev.watch_id);
    return;
  }
  if (ev.watch && ev.action !== "deleted") {
    applyProjectedWatch(ev.watch);
    return;
  }
  if (project?.request) invalidateWatchRead(project, ev.watch_id);
  else if (client && project) void refreshProjectWatches(client, pid);
  if (session && session.request) invalidateWatchRead(session, ev.watch_id);
  else if (client && session && ev.session_id) void refreshSessionWatches(client, ev.session_id);
}

export function applyWatchRunUpdatedEvent(
  ev: WatchRunEvent,
  client?: LycaonClient | null,
): void {
  const pid = ev.project_id.trim();
  const s = projectStates.get(pid);
  if (!s) return;
  const sw = s.standing.get(ev.watch_id);
  if (sw) {
    s.standing.set(ev.watch_id, applyRun(sw, ev.run));
    publishProjectWatches(pid);
  }
  if (s.request) invalidateWatchRead(s, ev.watch_id);
  else if (client) void refreshProjectWatches(client, pid);
}

export function invalidateWatchesForReconnect(
  client?: LycaonClient | null,
): void {
  for (const [pid, ps] of projectStates.entries()) {
    ps.request = undefined;
    ps.hydrated = false;
    ps.loading = false;
    ps.error = null;
    if (client) void refreshProjectWatches(client, pid);
    else publishProjectWatches(pid);
  }
  for (const [sid, ss] of sessionStates.entries()) {
    ss.request = undefined;
    ss.hydrated = false;
    ss.loading = false;
    ss.error = null;
    if (client) void refreshSessionWatches(client, sid);
    else publishSessionWatches(sid);
  }
}

function overflowWatermark(proposals: readonly AgentWatch[]): string {
  if (proposals.length < 4) return "";
  const firstHidden = proposals[2]?.handle ?? "";
  const newestHidden = proposals[proposals.length - 1]?.handle ?? "";
  return `${firstHidden}:${newestHidden}`;
}

export function isProposalOverflowHidden(
  sessionId: string,
  proposals: readonly AgentWatch[],
): boolean {
  if (proposals.length < 4) return false;
  const stored = hiddenOverflows()[sessionId.trim()];
  if (!stored) return false;
  return stored === overflowWatermark(proposals);
}

export function syncHiddenProposalOverflowsFromSnapshot(): void {
  if (appStateUnwritten("hiddenProposalOverflows")) return;
  setHiddenOverflows({
    ...(getAppStateSnapshot().hiddenProposalOverflows ?? {}),
  });
}

export function hideProposalOverflow(
  sessionId: string,
  proposals: readonly AgentWatch[],
): void {
  const sid = sessionId.trim();
  const mark = overflowWatermark(proposals);
  if (!sid || !mark) return;
  const next = {
    ...(getAppStateSnapshot().hiddenProposalOverflows ?? {}),
    ...untrack(hiddenOverflows),
    [sid]: mark,
  };
  setHiddenOverflows(next);
  void persistAppStateInBackground({ hiddenProposalOverflows: next });
  void flushAppState().catch(() => undefined);
}

export function retainProjectWatchesProject(projectId: string | null): void {
  const keep = projectId?.trim() ?? "";
  if (!keep) {
    projectStates.clear();
    sessionStates.clear();
    setPublishedProjects(new Map());
    setPublishedSessions(new Map());
    syncHiddenProposalOverflowsFromSnapshot();
    return;
  }
  let changed = false;
  for (const id of [...projectStates.keys()]) {
    if (id === keep) continue;
    projectStates.delete(id);
    changed = true;
  }
  if (changed) {
    setPublishedProjects(
      new Map([...untrack(publishedProjects)].filter(([id]) => id === keep)),
    );
  }
}
