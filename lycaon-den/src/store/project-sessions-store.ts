import { createStore, reconcile } from "solid-js";
import { createProjectionStore } from "./projection-store.ts";
import type { LycaonClient } from "../api/client.ts";
import type {
  ProjectBackgroundEvent,
  Session,
  SessionEvent,
  SessionSummary,
} from "../api/types.ts";
import {
  DEFAULT_CHAT_LIST_SORT,
  type ChatListSort,
} from "../../shared/app-state-types.ts";
import { SIDEBAR_CHATS_CAP, comparePinned } from "./projects-sidebar-model.ts";

export type ProjectSessionsState = {
  /** Project whose chats are loaded; null before a project is foregrounded. */
  projectId: string | null;
  /** Order the person chose for unpinned rows. */
  sort: ChatListSort;
  /** Order the installed unpinned rows were fetched in; differs from `sort`
   *  until the rows for a new order arrive. */
  rowsSort: ChatListSort;
  /** Every pinned chat plus the first unpinned chats in `sort` order. */
  rows: SessionSummary[];
  /** Active (non-archived) chats in the project, pinned or not. */
  total: number;
  loaded: boolean;
  error?: string;
};

/** Unpinned rows fetched past the visible cap, so a pin fills the list before the host answers. */
export const SIDEBAR_CHATS_FETCH_LIMIT = SIDEBAR_CHATS_CAP * 2;
/** Every pinned chat fits one page. */
const PINNED_FETCH_LIMIT = 200;

const REFRESH_DEBOUNCE_MS = 250;

type SidebarInventory = { rows: SessionSummary[]; total: number };

export type ProjectSessionsSseBus = {
  onSessionEvent: (cb: (ev: SessionEvent) => void) => () => void;
  onProjectBackgroundEvent?: (cb: (ev: ProjectBackgroundEvent) => void) => () => void;
};

export type ProjectSessionsStore = ReturnType<typeof createProjectSessionsStore>;

/** The sidebar row a freshly created session shows as. */
export function sessionSummaryFromSession(session: Session): SessionSummary {
  return {
    id: session.id,
    project_id: session.project_id,
    owner_person_id: session.owner_person_id,
    title: session.title,
    posture: session.posture,
    mode: session.mode,
    started: session.started,
    status: session.status,
    ...(session.pin_rank != null ? { pin_rank: session.pin_rank } : {}),
    message_count: 0,
    created_at: session.created_at,
    activity_at: session.activity_at,
  };
}

function createSidebarRow(initial: SessionSummary) {
  let current = { ...initial };
  const [published, publish] = createStore(current);
  // A keyed row remains the same object through refreshes and can read an edit
  // in the turn that made it. Solid still tracks each observed row field.
  const view = new Proxy({} as SessionSummary, {
    get(_target, key) {
      void Reflect.get(published, key);
      return Reflect.get(current, key);
    },
    has(_target, key) {
      void Reflect.has(published, key);
      return Reflect.has(current, key);
    },
    ownKeys() {
      Reflect.ownKeys(published);
      return Reflect.ownKeys(current);
    },
    getOwnPropertyDescriptor(_target, key) {
      const descriptor = Reflect.getOwnPropertyDescriptor(current, key);
      return descriptor && { ...descriptor, writable: false };
    },
  });
  function replace(row: SessionSummary) {
    current = { ...row };
    publish(reconcile(current));
  }
  return {
    view,
    replace,
    patch(patch: Partial<SessionSummary>) {
      replace({ ...current, ...patch });
    },
  };
}

/** The sidebar's chat inventory, refreshed by session events and local mutations. */
export function createProjectSessionsStore(
  getClient: () => LycaonClient | null,
  sse: ProjectSessionsSseBus,
) {
  let current: ProjectSessionsState = {
    projectId: null,
    sort: DEFAULT_CHAT_LIST_SORT,
    rowsSort: DEFAULT_CHAT_LIST_SORT,
    rows: [],
    total: 0,
    loaded: false,
  };
  const [published, publish] = createStore({ ...current }, { shallow: true });
  const state: ProjectSessionsState = {
    get projectId() { void published.projectId; return current.projectId; },
    get sort() { void published.sort; return current.sort; },
    get rowsSort() { void published.rowsSort; return current.rowsSort; },
    get rows() { void published.rows; return current.rows; },
    get total() { void published.total; return current.total; },
    get loaded() { void published.loaded; return current.loaded; },
    get error() { void published.error; return current.error; },
  };
  function setState(patch: Partial<ProjectSessionsState>) {
    current = { ...current, ...patch };
    publish((draft) => {
      Object.assign(draft, patch);
    });
  }

  let generation = 0;
  let refreshTimer: ReturnType<typeof setTimeout> | undefined;
  /** Rows as the host last listed them, before pending edits. */
  let hostRows: SessionSummary[] = [];
  /** A person's edits shown over host rows until the host answers them. */
  const holds = new Map<string, { patch: Partial<SessionSummary>; token: object }>();
  let displayedRows = new Map<string, ReturnType<typeof createSidebarRow>>();
  function projectRows(rows: readonly SessionSummary[], retain: boolean): SessionSummary[] {
    const next = new Map<string, ReturnType<typeof createSidebarRow>>();
    const views = rows.map((row) => {
      const held = holds.get(row.id);
      const summary = held ? { ...row, ...held.patch } : row;
      const existing = retain ? displayedRows.get(row.id) : undefined;
      existing?.replace(summary);
      const entry = existing ?? createSidebarRow(summary);
      next.set(row.id, entry);
      return entry.view;
    });
    displayedRows = next;
    if (retain && views.length === current.rows.length && views.every((row, index) => row === current.rows[index])) {
      return current.rows;
    }
    return views;
  }
  const setRowFields = (sessionId: string, patch: Partial<SessionSummary>) => {
    displayedRows.get(sessionId)?.patch(patch);
  };
  let cacheClient: LycaonClient | null = null;
  const cache = createProjectionStore<SidebarInventory>(32);
  const cacheFor = (client: LycaonClient) => {
    if (cacheClient !== client) {
      cache.clear();
      cacheClient = client;
    }
    return cache;
  };
  const cacheKey = (projectId: string, sort: ChatListSort) => `${projectId}\0${sort}`;

  async function fetchAllPinned(
    client: LycaonClient,
    projectId: string,
  ): Promise<{ sessions: SessionSummary[]; total: number }> {
    const sessions: SessionSummary[] = [];
    const seenCursors = new Set<string>();
    let cursor: string | undefined;
    let total = 0;
    for (;;) {
      const page = await client.listProjectSessions(projectId, {
        pinned: true,
        sort: "pin",
        limit: PINNED_FETCH_LIMIT,
        ...(cursor ? { cursor } : {}),
      });
      if (cursor === undefined) total = page.total;
      sessions.push(...page.sessions);
      const next = page.next_cursor;
      if (!next || seenCursors.has(next)) break;
      seenCursors.add(next);
      cursor = next;
    }
    return { sessions, total };
  }

  async function fetchInventory(
    client: LycaonClient,
    projectId: string,
    sort: ChatListSort,
  ): Promise<SidebarInventory> {
    const [pinned, chats] = await Promise.all([
      fetchAllPinned(client, projectId),
      client.listProjectSessions(projectId, { pinned: false, sort, limit: SIDEBAR_CHATS_FETCH_LIMIT }),
    ]);
    // Two separate reads: a pin committing between them lists the chat in both.
    const seen = new Set<string>();
    const rows = [...pinned.sessions, ...chats.sessions].filter((row) => !seen.has(row.id) && seen.add(row.id));
    return { rows, total: pinned.total + chats.total };
  }

  async function load(projectId: string, sort: ChatListSort, refresh = false): Promise<void> {
    const client = getClient();
    if (!client) return;
    const gen = ++generation;
    const record = cacheFor(client).get(cacheKey(projectId, sort));
    if (refresh) record.invalidate();
    const release = record.retain();
    try {
      const inventory = await record.read(() => fetchInventory(client, projectId, sort));
      if (gen !== generation || state.projectId !== projectId || state.sort !== sort || client !== getClient()) return;
      if (inventory) {
        hostRows = inventory.rows.map((r) => ({ ...r }));
        setState({
          rows: projectRows(inventory.rows, true),
          rowsSort: sort,
          total: inventory.total,
          loaded: true,
          error: undefined,
        });
      } else {
        const result = record.state();
        if (result.state === "error") setState({ loaded: true, error: result.message });
      }
    } finally {
      release();
      cache.trim();
    }
  }

  /** Shows the retained inventory for a project and order at once, then revalidates. */
  function present(projectId: string | null, sort: ChatListSort): void {
    generation++;
    clearTimeout(refreshTimer);
    const client = getClient();
    const retained = projectId && client ? cacheFor(client).get(cacheKey(projectId, sort)).value() : undefined;
    hostRows = (retained?.rows ?? []).map((r) => ({ ...r }));
    setState({
      projectId,
      sort,
      rowsSort: sort,
      rows: projectRows(retained?.rows ?? [], false),
      total: retained?.total ?? 0,
      loaded: retained !== undefined,
      error: undefined,
    });
    if (projectId) void load(projectId, sort, true);
  }

  function setProject(projectId: string | null): void {
    if (state.projectId === projectId) return;
    present(projectId, state.sort);
  }

  /** Pins and the current rows stay while the rows for the new order load. */
  function setSort(sort: ChatListSort): void {
    if (state.sort === sort) return;
    generation++;
    setState({ sort });
    if (state.projectId) void load(state.projectId, sort, true);
  }

  async function refresh(): Promise<void> {
    clearTimeout(refreshTimer);
    if (state.projectId) await load(state.projectId, state.sort, true);
  }

  function scheduleRefresh(): void {
    if (!state.projectId) return;
    clearTimeout(refreshTimer);
    refreshTimer = setTimeout(() => void refresh(), REFRESH_DEBOUNCE_MS);
  }

  sse.onSessionEvent(() => scheduleRefresh());
  sse.onProjectBackgroundEvent?.((ev) => {
    if (!state.projectId || ev.project_id !== state.projectId) return;
    const sessionId = ev.session_id?.trim();
    if (sessionId && (ev.action === "started" || ev.action === "ended")) {
      const delta = ev.action === "started" ? 1 : -1;
      const entry = displayedRows.get(sessionId);
      if (entry) {
        const nextCount = Math.max(0, (entry.view.background_running ?? 0) + delta);
        entry.patch({ background_running: nextCount });
      }
      const hostRow = hostRows.find((r) => r.id === sessionId);
      if (hostRow) {
        hostRow.background_running = Math.max(0, (hostRow.background_running ?? 0) + delta);
      }
      retainLocalRows();
    }
    scheduleRefresh();
  });

  function retainLocalRows(): void {
    const projectId = state.projectId;
    const client = getClient();
    if (!projectId || !client) return;
    const record = cacheFor(client).get(cacheKey(projectId, state.sort));
    record.publish({
      rows: structuredClone(state.rows.map((row) => ({ ...row }))),
      total: state.total,
    });
    record.invalidate();
  }

  /** Shows `patches` at once and over any reload until `send` settles; a failure
   *  restores the host's fields and rethrows. A newer patch to a row wins. */
  async function applyRowPatches(
    patches: ReadonlyMap<string, Partial<SessionSummary>>,
    send: () => Promise<unknown>,
  ): Promise<void> {
    const token = {};
    for (const [sessionId, patch] of patches) {
      holds.set(sessionId, { patch, token });
      setRowFields(sessionId, patch);
    }
    const settle = (sessionId: string) => {
      if (holds.get(sessionId)?.token !== token) return false;
      holds.delete(sessionId);
      return true;
    };
    try {
      await send();
    } catch (error) {
      for (const [sessionId, patch] of patches) {
        if (!settle(sessionId)) continue;
        const host = hostRows.find((r) => r.id === sessionId);
        if (!host) continue;
        setRowFields(
          sessionId,
          Object.fromEntries(
            Object.keys(patch).map((key) => [key, host[key as keyof SessionSummary]]),
          ) as Partial<SessionSummary>,
        );
      }
      throw error;
    }
    for (const sessionId of patches.keys()) settle(sessionId);
  }

  return {
    state,
    setProject,
    setSort,
    refresh,
    applyRowPatches,
    /** The rank a pin appended now would take. */
    nextPinRank(): number {
      return state.rows.reduce((max, row) => Math.max(max, row.pin_rank ?? 0), 0) + 1;
    },
    /** Pinned chats in pin order, as shown. */
    pinnedIds(): string[] {
      return state.rows.filter((row) => row.pin_rank != null).sort(comparePinned).map((row) => row.id);
    },
    /** A session this window just created shows at once; refresh reconciles after. */
    insertRow(row: SessionSummary): void {
      if (state.projectId !== row.project_id) return;
      if (displayedRows.has(row.id)) return;
      hostRows = [{ ...row }, ...hostRows];
      const entry = createSidebarRow(row);
      displayedRows.set(row.id, entry);
      setState({ rows: [entry.view, ...state.rows], total: state.total + 1 });
      retainLocalRows();
    },
    /** Optimistic local removal (archive/delete); refresh reconciles after. */
    removeRow(sessionId: string): void {
      if (!displayedRows.delete(sessionId)) return;
      setState({
        rows: state.rows.filter((r) => r.id !== sessionId),
        total: Math.max(0, state.total - 1),
      });
      retainLocalRows();
    },
  };
}
