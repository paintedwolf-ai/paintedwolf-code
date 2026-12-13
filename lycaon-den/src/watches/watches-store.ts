import { RunWindow } from "./run-window.ts";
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

type ProjectState = {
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
  hydrated: boolean;
  loading: boolean;
  error: string | null;
  generation: number;
};

type SessionState = {
  watches: Map<string, AgentWatch>;
  receipts: Map<string, AgentWatchReceipt>;
  revisions: Map<string, number>;
  hydrated: boolean;
  loading: boolean;
  error: string | null;
  generation: number;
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
      generation: 0,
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
      generation: 0,
    };
    sessionStates.set(sessionId, s);
  }
  return s;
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

function applyProjectWatchesSnapshot(
  projectId: string,
  snap: ProjectWatchListResponse,
): void {
  const id = projectId.trim();
  if (!id) return;
  const s = getProjectState(id);
  s.loading = false;
  if (snap.sequence < s.snapshot) {
    publishProjectWatches(id);
    return;
  }
  s.snapshot = snap.sequence;
  s.sequence = Math.max(s.sequence, snap.sequence);
  s.runs.replace(snap.runs, snap.sequence);
  const ids = new Set(snap.watches.map((item) => item.watch_id));
  for (const map of [s.standing, s.agent]) {
    for (const key of map.keys()) {
      if (!ids.has(key) && (s.changes.get(key) ?? 0) <= snap.sequence) map.delete(key);
    }
  }
  for (const item of snap.watches) {
    if (s.deleted.has(item.watch_id) ||
        (s.changes.get(item.watch_id) ?? 0) > snap.sequence ||
        (s.revisions.get(item.watch_id) ?? 0) > item.revision) continue;
    s.revisions.set(item.watch_id, item.revision);
    if (item.standing_watch) {
      s.standing.set(item.watch_id, item.standing_watch);
      s.runs.mergeStanding(item.standing_watch);
    } else if (item.agent_watch) {
      s.agent.set(item.watch_id, item.agent_watch);
      upsertSessionWatchInternal(item.agent_watch);
    }
  }
  s.hasUnpriced = [...s.standing.values()].some((w) => w.state === "enabled" && w.allow_unpriced);
  s.hydrated = true;
  s.loading = false;
  s.error = null;
  publishProjectWatches(id);
}

function upsertSessionWatchInternal(
  watch: AgentWatch,
  receipt?: AgentWatchReceipt,
): void {
  const sid = watch.session_id.trim();
  if (!sid) return;
  const s = getSessionState(sid);
  const prevRev = s.revisions.get(watch.watch_id) ?? 0;
  if (watch.revision < prevRev) return;
  s.revisions.set(watch.watch_id, watch.revision);
  s.watches.set(watch.handle, watch);
  const finalRec = receipt ?? watch.final_receipt;
  if (finalRec) s.receipts.set(watch.handle, finalRec);
  publishSessionWatches(sid);
}

function applySessionWatchesSnapshot(
  sessionId: string,
  snap: AgentWatchListResponse,
): void {
  const sid = sessionId.trim();
  if (!sid) return;
  const s = getSessionState(sid);
  const ids = new Set(snap.watches.map((watch) => watch.handle));
  for (const handle of s.watches.keys()) {
    if (!ids.has(handle)) s.watches.delete(handle);
  }
  for (const w of snap.watches) {
    if ((s.revisions.get(w.watch_id) ?? 0) > w.revision) continue;
    s.revisions.set(w.watch_id, w.revision);
    s.watches.set(w.handle, w);
    if (w.final_receipt) s.receipts.set(w.handle, w.final_receipt);
  }
  s.hydrated = true;
  s.loading = false;
  s.error = null;
  publishSessionWatches(sid);
}

export function upsertStandingWatchInStore(sw: StandingWatch): void {
  const pid = sw.project_id.trim();
  if (!pid) return;
  const s = getProjectState(pid);
  const prevRev = s.revisions.get(sw.watch_id) ?? 0;
  if (sw.revision < prevRev || s.deleted.has(sw.watch_id)) return;
  s.runs.mergeStanding(sw);
  s.revisions.set(sw.watch_id, sw.revision);
  s.standing.set(sw.watch_id, sw);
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
  upsertSessionWatchInternal(watch, receipt);
  const pid = watch.project_id.trim();
  if (pid && projectStates.has(pid)) {
    const ps = getProjectState(pid);
    if ((ps.revisions.get(watch.watch_id) ?? 0) > watch.revision) return;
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
  const gen = ++s.generation;
  s.loading = true;
  publishProjectWatches(pid);
  try {
    const res = await client.listProjectWatches(pid, { owner: "all" });
    if (s.generation !== gen || projectStates.get(pid) !== s) return;
    applyProjectWatchesSnapshot(pid, res);
  } catch (err) {
    if (s.generation !== gen) return;
    s.loading = false;
    s.error = err instanceof Error ? err.message : String(err);
    publishProjectWatches(pid);
  } finally {
    if (s.generation === gen && s.resync && projectStates.get(pid) === s) {
      s.resync = false;
      void refreshProjectWatches(client, pid);
    }
  }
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
  const gen = ++s.generation;
  s.loading = true;
  publishSessionWatches(sid);
  try {
    const res = await client.listWatches(sid);
    if (s.generation !== gen || sessionStates.get(sid) !== s) return;
    applySessionWatchesSnapshot(sid, res);
  } catch (err) {
    if (s.generation !== gen) return;
    s.loading = false;
    s.error = err instanceof Error ? err.message : String(err);
    publishSessionWatches(sid);
  }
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
  if (ev.action === "deleted") {
    removeStandingWatchFromStore(pid, ev.watch_id);
    if (client && ev.session_id) {
      void refreshSessionWatches(client, ev.session_id);
    }
    return;
  }
  if (ev.watch) {
    applyProjectedWatch(ev.watch);
    return;
  }
  if (client && pid && projectStates.has(pid)) {
    void refreshProjectWatches(client, pid);
  }
  if (client && ev.session_id && sessionStates.has(ev.session_id)) {
    void refreshSessionWatches(client, ev.session_id);
  }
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
    ps.generation++;
    ps.client = undefined;
    // The generated client can share a pending GET across reconnects.
    // Read again after that request settles, even if no event follows.
    ps.resync ||= ps.loading;
    ps.hydrated = false;
    ps.loading = false;
    ps.error = null;
    if (client) void refreshProjectWatches(client, pid);
    else publishProjectWatches(pid);
  }
  for (const [sid, ss] of sessionStates.entries()) {
    ss.generation++;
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
