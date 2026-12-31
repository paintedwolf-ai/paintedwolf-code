import { invalidateWatchRead, readWatchSnapshot, type WatchSnapshotState } from "./watch-snapshot.ts";
import { RunWindow } from "./run-window.ts";
import { createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type {
  AgentWatch,
  AgentWatchListResponse,
  AgentWatchReceipt,
  ProjectWatch,
  ProjectWatchSnapshot,
  StandingWatch,
  WatchEvent,
  WatchRun,
  WatchRunEvent,
} from "../api/types.ts";
import { persistAppStateInBackground } from "../store/app-state-background-write.ts";
import { projectWatchPayload } from "./project-watch-payload.ts";
import {
  appStateUnwritten,
  flushAppState,
  getAppStateSnapshot,
} from "../store/app-state-snapshot.ts";

type ProjectWatchesView = {
  readonly projectId: string;
  readonly hydrated: boolean;
  readonly loading: boolean;
  readonly error: string | null;
  readonly standingWatches: readonly StandingWatch[];
  readonly standingById: ReadonlyMap<string, StandingWatch>;
  readonly liveAgentWatches: readonly AgentWatch[];
  readonly outstandingRuns: readonly WatchRun[];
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
  client?: LycaonClient;
  runs: RunWindow;
  deleted: Set<string>;
  changes: Map<string, number>;
  sequence: number;
  snapshot: number;
  resync: boolean;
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
      runs: new RunWindow(),
      deleted: new Set(),
      changes: new Map(),
      sequence: 0,
      snapshot: -1,
      resync: false,
      standing: new Map(),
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

const WATCH_RUN_NEEDS_ATTENTION = {
  pending: false,
  queued: false,
  running: false,
  waiting_for_owner: true,
  completed: false,
  failed: false,
  fenced: false,
  canceled: false,
  skipped_overlap: false,
  skipped_unchanged: false,
  skipped_daily_cap: false,
  skipped_busy: false,
  missed: false,
} as const satisfies Record<WatchRun["status"], boolean>;

const STANDING_WATCH_PAUSE_REASON_ALERT = {
  person: false,
  consecutive_failures: true,
  source_unavailable: true,
  target_unavailable: true,
  owner_access_revoked: false,
} as const satisfies Record<NonNullable<StandingWatch["state_reason"]>, boolean>;

export function isStandingWatchAlertPaused(
  watch: Pick<StandingWatch, "state" | "state_reason">,
): boolean {
  return (
    watch.state === "paused" &&
    watch.state_reason != null &&
    STANDING_WATCH_PAUSE_REASON_ALERT[watch.state_reason]
  );
}


function buildProjectView(
  projectId: string,
  s: ProjectState,
): ProjectWatchesView {
  const { standing, outstandingRuns, recentlyEndedRuns } = s.runs.project(
    [...s.standing.values()], s.deleted, () => publishProjectWatches(projectId),
  );
  const allStanding = standing.sort((a, b) => {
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

  const needsAttention = standingWatches.some(
    (w) =>
      w.state === "disabled" ||
      isStandingWatchAlertPaused(w) ||
      (w.active_run != null && WATCH_RUN_NEEDS_ATTENTION[w.active_run.status]),
  );

  return {
    projectId,
    hydrated: s.hydrated,
    loading: s.loading,
    error: s.error,
    standingWatches,
    standingById,
    liveAgentWatches,
    outstandingRuns,
    recentlyEndedRuns,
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
  outstandingRuns: [],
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

function applyProjectWatchesSnapshot(s: ProjectState, snap: ProjectWatchSnapshot, changed: ReadonlySet<string>) {
  if (snap.sequence < s.snapshot) return;
  s.snapshot = snap.sequence;
  s.sequence = Math.max(s.sequence, snap.sequence);
  s.runs.replace(snap.runs, snap.sequence);
  const standing = new Map<string, StandingWatch>();
  const agent = new Map<string, AgentWatch>();
  const preserve = (id: string) => changed.has(id) || (s.changes.get(id) ?? 0) > snap.sequence;
  for (const [id, sw] of s.standing) if (preserve(id)) standing.set(id, sw);
  for (const [id, w] of s.agent) if (preserve(id)) agent.set(id, w);
  for (const item of snap.watches) {
    const id = item.watch_id;
    if (s.deleted.has(id)) continue;
    const routed = projectWatchPayload(item);
    if (routed?.kind === "standing") {
      const previous = standing.get(id) ?? s.standing.get(id);
      const incoming = routed.watch;
      const keepPrevious =
        previous != null &&
        (incoming.revision < previous.revision ||
          (preserve(id) && incoming.revision <= previous.revision));
      const next = keepPrevious ? previous : incoming;
      standing.set(id, next);
      s.revisions.set(id, next.revision);
      s.runs.mergeStanding(next);
    } else if (routed?.kind === "agent") {
      const previous = agent.get(id) ?? s.agent.get(id);
      if (preserve(id) && previous && routed.watch.revision <= previous.revision) {
        continue;
      }
      const watch = upsertSessionWatchInternal(routed.watch);
      if (!watch || watch.state !== "live") {
        agent.delete(id);
        continue;
      }
      agent.set(id, watch);
      s.revisions.set(id, watch.revision);
    }
  }
  s.standing = standing;
  s.agent = agent;
  s.hasUnpriced = changed.size || s.sequence > snap.sequence ? [...standing.values()].some(w => w.state === "enabled" && w.allow_unpriced)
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

export function hasProjectWatchesState(projectId: string): boolean {
  const pid = projectId.trim();
  return pid !== "" && projectStates.has(pid);
}

export function upsertStandingWatchInStore(sw: StandingWatch): void {
  const pid = sw.project_id.trim();
  if (!pid) return;
  const s = getProjectState(pid);
  const prevRev = s.revisions.get(sw.watch_id) ?? 0;
  if (s.deleted.has(sw.watch_id) || sw.revision < prevRev) return;
  invalidateWatchRead(s, sw.watch_id);
  s.revisions.set(sw.watch_id, sw.revision);
  s.runs.mergeStanding(sw);
  s.standing.set(sw.watch_id, sw);
  s.hasUnpriced = [...s.standing.values()].some(
    (w) => w.state === "enabled" && w.allow_unpriced,
  );
  publishProjectWatches(pid);
}

/** Counts removals per watch; outlives the project state, which is dropped when the project closes. */
const standingRemovals = new Map<string, number>();

/** Changes when the watch is removed, so an answer to an earlier write can tell it came too late. */
export function standingWatchRemovals(projectId: string, watchId: string): number {
  return standingRemovals.get(`${projectId.trim()}\u0000${watchId}`) ?? 0;
}

export function removeStandingWatchFromStore(
  projectId: string,
  watchId: string,
): void {
  const pid = projectId.trim();
  if (!pid) return;
  standingRemovals.set(`${pid}\u0000${watchId}`, standingWatchRemovals(pid, watchId) + 1);
  const s = projectStates.get(pid);
  if (!s) return;
  invalidateWatchRead(s, watchId);
  s.deleted.add(watchId);
  s.standing.delete(watchId);
  s.agent.delete(watchId);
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
  s.client = client;
  await readWatchSnapshot(s, () => projectStates.get(pid) === s,
    () => {
      s.resync = false;
      return client.getProjectWatchSnapshot(pid, { owner: "all" });
    },
    (snapshot, changed) => applyProjectWatchesSnapshot(s, snapshot, changed), () => publishProjectWatches(pid));
  if (!s.loading && s.resync && projectStates.get(pid) === s) void refreshProjectWatches(client, pid);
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
  const routed = projectWatchPayload(pw);
  if (routed?.kind === "standing") {
    upsertStandingWatchInStore(routed.watch);
  } else if (routed?.kind === "agent") {
    upsertAgentWatchInStore(routed.watch);
  }
}

function observeSequence(pid: string, s: ProjectState, sequence: number, client?: LycaonClient | null) {
  const gap = sequence > s.sequence + 1;
  s.sequence = Math.max(s.sequence, sequence);
  client ??= s.client;
  if (!gap || !client) return;
  if (s.loading) s.resync = true;
  else void refreshProjectWatches(client, pid);
}

export function applyWatchUpdatedEvent(
  ev: WatchEvent,
  client?: LycaonClient | null,
): void {
  const pid = ev.project_id.trim();
  if (!pid) return;
  const state = getProjectState(pid);
  if (ev.sequence <= state.snapshot || ev.sequence <= (state.changes.get(ev.watch_id) ?? -1)) return;
  state.changes.set(ev.watch_id, ev.sequence);
  observeSequence(pid, state, ev.sequence, client);
  const session = ev.session_id && sessionStates.get(ev.session_id);
  if (ev.action === "deleted" && ev.owner_kind === "person") {
    removeStandingWatchFromStore(pid, ev.watch_id);
    return;
  }
  if (ev.watch && ev.action !== "deleted") {
    applyProjectedWatch(ev.watch);
    return;
  }
  if (state.request) invalidateWatchRead(state, ev.watch_id);
  else if (client) void refreshProjectWatches(client, pid);
  if (session && session.request) invalidateWatchRead(session, ev.watch_id);
  else if (client && session && ev.session_id) void refreshSessionWatches(client, ev.session_id);
}

export function applyWatchRunUpdatedEvent(
  ev: WatchRunEvent,
  client?: LycaonClient | null,
): void {
  const pid = ev.project_id.trim();
  if (!pid) return;
  const s = getProjectState(pid);
  if (ev.run.sequence <= s.snapshot) return;
  observeSequence(pid, s, ev.run.sequence, client);
  s.runs.merge(ev.run);
  publishProjectWatches(pid);
}

export function invalidateWatchesForReconnect(
  client?: LycaonClient | null,
): void {
  for (const [pid, ps] of projectStates.entries()) {
    ps.refreshAfterReconnect ||= ps.loading;
    ps.client = undefined;
    ps.request = undefined;
    ps.hydrated = false;
    ps.loading = false;
    ps.error = null;
    if (client) void refreshProjectWatches(client, pid);
    else publishProjectWatches(pid);
  }
  for (const [sid, ss] of sessionStates.entries()) {
    ss.refreshAfterReconnect ||= ss.loading;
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
    for (const state of projectStates.values()) state.runs.dispose();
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
    projectStates.get(id)?.runs.dispose();
    projectStates.delete(id);
    changed = true;
  }
  if (changed) {
    setPublishedProjects(
      new Map([...untrack(publishedProjects)].filter(([id]) => id === keep)),
    );
  }
}
