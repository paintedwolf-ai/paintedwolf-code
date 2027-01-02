/**
 * Review's live rows: files an agent is changing now. A row that landed is held
 * until the comparison has read past its landing, so the file moves from the
 * live row into the landed list without leaving it. Editing that ends without
 * landing stays shown, as past, for the agent linger time.
 */

import type {
  AgentSessionPresence,
  SourceChange,
} from "../../api/types.ts";
import {
  AGENT_ACTIVITY_KIND,
  AGENT_INTENT_STATE,
  SOURCE_CHANGE_ORIGIN,
} from "../../api/vocab.generated.ts";
import { Linger, type Lingered } from "../../ui/linger.ts";
import { AGENT_DRAFT_FILE_STATE, AGENT_FILE_STATE_RANK, AGENT_LINGER_MS } from "../components/agent-presence.ts";
import {
  reviewRowKey,
  type ReviewChangeStats,
  type ReviewLiveRow,
  type ReviewLiveState,
  type ShownLiveRow,
} from "./review-model.ts";
import {
  scopeClaimedEpoch,
  scopeSettledEpoch,
  subscribeScopeSettled,
} from "../tree/scope-resolution.ts";

/** Stats are kept for this many recent landings. */
export const REVIEW_STATS_MAX = 200;
/** Subscribers re-render at most this often while events stream. */
export const REVIEW_LIVE_COALESCE_MS = 180;

function liveSessionKey(rootId: string, path: string, chatId: string, turn: number): string {
  return `${reviewRowKey(rootId, path)}\0${chatId}\0${turn}`;
}

/** Every file an agent is about to change, keyed per chat/turn so concurrent chats stay distinct. */
export function projectLiveRows(
  sessions: ReadonlyMap<string, AgentSessionPresence>,
): Map<string, ReviewLiveRow> {
  const out = new Map<string, ReviewLiveRow>();
  const add = (
    presence: AgentSessionPresence,
    rootId: string,
    path: string,
    state: ReviewLiveState,
    ids: { toolCallId?: string; jobId?: string },
  ) => {
    if (!rootId.trim() || !path.trim()) return;
    const key = liveSessionKey(rootId, path, presence.session_id, presence.turn);
    const held = out.get(key);
    const toolCallIds = [...(held?.toolCallIds ?? []), ...(ids.toolCallId ? [ids.toolCallId] : [])];
    const jobIds = [...(held?.jobIds ?? []), ...(ids.jobId ? [ids.jobId] : [])];
    const stronger = !held || AGENT_FILE_STATE_RANK[state] < AGENT_FILE_STATE_RANK[held.state];
    out.set(key, {
      rootId,
      path,
      state: stronger ? state : held.state,
      chatId: stronger ? presence.session_id : held.chatId,
      chatTitle: stronger ? presence.title?.trim() ?? "" : held.chatTitle,
      turn: stronger ? presence.turn : held.turn,
      toolCallIds: [...new Set(toolCallIds)],
      jobIds: [...new Set(jobIds)],
    });
  };
  for (const presence of sessions.values()) {
    for (const intent of presence.intents) {
      add(presence, intent.root_id, intent.path, intent.state === AGENT_INTENT_STATE.AWAITING_APPROVAL ? "waiting" : "editing",
        { toolCallId: intent.tool_call_id, jobId: intent.worker_id });
    }
    for (const activity of presence.activities) {
      if (activity.kind !== AGENT_ACTIVITY_KIND.EDITING) continue;
      add(presence, activity.root_id, activity.path, "editing",
        { toolCallId: activity.tool_call_id, jobId: activity.worker_id });
    }
    for (const draft of presence.worker_drafts) {
      add(presence, draft.root_id, draft.path, AGENT_DRAFT_FILE_STATE[draft.state], { jobId: draft.worker_id });
    }
  }
  return out;
}

/** A landing matches by call/job or turn when known, falling back to chat only when neither is known. */
function landingOf(row: ReviewLiveRow, change: SourceChange): boolean {
  const toolCallId = change.tool_call_id?.trim();
  const jobId = change.worker_id?.trim();
  if (toolCallId && row.toolCallIds.includes(toolCallId)) return true;
  if (jobId && row.jobIds.includes(jobId)) return true;
  if (toolCallId || jobId) return false;
  if (change.origin !== SOURCE_CHANGE_ORIGIN.AGENT || change.session_id?.trim() !== row.chatId) {
    return false;
  }
  const turn = typeof change.turn === "number" && change.turn > 0 ? change.turn : undefined;
  if (turn !== undefined) return row.turn === turn;
  return true;
}

type Landing = {
  /** The newest resolve claimed when the landing arrived; a later answer has read it. */
  epoch: number;
  row: ReviewLiveRow;
};

type ProjectLive = {
  live: Map<string, ReviewLiveRow>;
  landed: Map<string, Landing>;
  /** `null` while a landing's stats are not yet known. */
  stats: Map<string, ReviewChangeStats | null>;
  /** In order of appearance; a past row can still match a late landing. */
  shown: ReadonlyMap<string, Lingered<ReviewLiveRow>>;
  rows: readonly ShownLiveRow[];
  linger: Linger<ReviewLiveRow>;
  /** Linger callbacks skip rendering while set; publish renders once after. */
  publishing: boolean;
};

export type ReviewLiveSnapshot = {
  rows: readonly ShownLiveRow[];
  stats: ReadonlyMap<string, ReviewChangeStats>;
};

const byProject = new Map<string, ProjectLive>();
const listeners = new Set<(projectId: string) => void>();

function notify(projectId: string): void {
  for (const fn of listeners) fn(projectId);
}

function render(projectId: string, state: ProjectLive): void {
  state.rows = [...state.shown.values()].map(({ value, phase }) => ({ ...value, phase }));
  notify(projectId);
}

function ensure(projectId: string): ProjectLive {
  let state = byProject.get(projectId);
  if (!state) {
    const created: ProjectLive = {
      live: new Map(),
      landed: new Map(),
      stats: new Map(),
      shown: new Map(),
      rows: [],
      publishing: false,
      // Only editing lingers; a released landing is in the landed list by then.
      linger: new Linger<ReviewLiveRow>((shown) => {
        created.shown = shown;
        if (!created.publishing) render(projectId, created);
      }, { lingerMs: AGENT_LINGER_MS, lingers: (row) => row.state === "editing" }),
    };
    state = created;
    byProject.set(projectId, state);
  }
  return state;
}

function publish(projectId: string, state: ProjectLive): void {
  const active = new Map(state.live);
  for (const [key, landing] of state.landed) {
    if (!active.has(key)) active.set(key, { ...landing.row, state: "landing" });
  }
  state.publishing = true;
  try {
    state.linger.update(active);
  } finally {
    state.publishing = false;
  }
  render(projectId, state);
}

/** Replaces the live rows with what the host's presence says now. */
export function syncReviewPresence(
  projectId: string,
  sessions: ReadonlyMap<string, AgentSessionPresence>,
): void {
  const id = projectId.trim();
  if (!id) return;
  const state = ensure(id);
  state.live = projectLiveRows(sessions);
  publish(id, state);
}

/**
 * Notes a change that landed in the project's own files. A live row it
 * finishes is held until the comparison answers from after it.
 */
export function noteReviewLanding(projectId: string, change: SourceChange): void {
  const id = projectId.trim();
  const path = change.path?.trim();
  if (!id || !path) return;
  const state = ensure(id);
  const rootId = change.root_id?.trim() ?? "";
  const fileKey = reviewRowKey(rootId, path);
  state.stats.delete(fileKey);
  state.stats.set(fileKey, null);
  while (state.stats.size > REVIEW_STATS_MAX) {
    const oldest = state.stats.keys().next().value;
    if (oldest === undefined) break;
    state.stats.delete(oldest);
  }
  const candidates = new Map<string, ReviewLiveRow>();
  for (const [sessionKey, row] of state.live) {
    if (row.rootId === rootId && row.path === path) candidates.set(sessionKey, row);
  }
  for (const [sessionKey, lingered] of state.shown) {
    if (!candidates.has(sessionKey) && lingered.value.rootId === rootId && lingered.value.path === path) {
      candidates.set(sessionKey, lingered.value);
    }
  }
  let matched = false;
  const epoch = scopeClaimedEpoch(id);
  for (const [sessionKey, row] of candidates) {
    if (landingOf(row, change)) {
      state.landed.set(sessionKey, { epoch, row });
      matched = true;
    }
  }
  if (matched) {
    publish(id, state);
    return;
  }
  notify(id);
}

/** Attaches line counts to the newest landing of a file, once. */
export function noteReviewChangeStats(
  projectId: string,
  rootId: string,
  path: string,
  stats: ReviewChangeStats,
): void {
  const state = byProject.get(projectId.trim());
  const key = reviewRowKey(rootId, path);
  if (!state || state.stats.get(key) !== null) return;
  state.stats.set(key, stats);
  notify(projectId.trim());
}

function releaseCaughtUp(projectId: string): void {
  const state = byProject.get(projectId);
  if (!state || state.landed.size === 0) return;
  const settled = scopeSettledEpoch(projectId);
  let released = false;
  for (const [key, landing] of state.landed) {
    if (settled <= landing.epoch) continue;
    state.landed.delete(key);
    released = true;
  }
  if (released) publish(projectId, state);
}

subscribeScopeSettled(releaseCaughtUp);

export function reviewLiveSnapshot(projectId: string): ReviewLiveSnapshot {
  const state = byProject.get(projectId.trim());
  if (!state) return { rows: [], stats: new Map() };
  const stats = new Map<string, ReviewChangeStats>();
  for (const [key, value] of state.stats) if (value) stats.set(key, value);
  return { rows: state.rows, stats };
}

/** Subscribes with an immediate leading and a throttled trailing notification. */
export function subscribeReviewLive(projectId: string, fn: () => void): () => void {
  const id = projectId.trim();
  let timer: ReturnType<typeof setTimeout> | null = null;
  let lastRun = 0;
  const listener = (changed: string) => {
    if (changed !== id) return;
    const since = Date.now() - lastRun;
    if (since >= REVIEW_LIVE_COALESCE_MS) {
      lastRun = Date.now();
      fn();
      return;
    }
    if (timer != null) return;
    timer = setTimeout(() => {
      timer = null;
      lastRun = Date.now();
      fn();
    }, REVIEW_LIVE_COALESCE_MS - since);
  };
  listeners.add(listener);
  return () => {
    if (timer != null) clearTimeout(timer);
    listeners.delete(listener);
  };
}

export function resetReviewLiveForTests(): void {
  for (const state of byProject.values()) state.linger.dispose();
  byProject.clear();
}
