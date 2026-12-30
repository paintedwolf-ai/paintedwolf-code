import { createStore, snapshot } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type { Project, ProjectEvent } from "../api/types.ts";
import { syncCachedProjectsToDisk } from "../chat/session/session-chat-persist.ts";
import { clearOutsideRoot, recordOutsideRoot } from "../files/source/outside-namespace.ts";
import { toProjectSummary, type ProjectSummary } from "../project/project-summary.ts";
import type { CachedProject } from "../../shared/app-state-types.ts";
import { cachedToProject } from "./boot-cache-model.ts";
import {
  type LoadState,
  isLoaded,
  loadFailed,
  loaded,
  unloaded,
} from "./load-state.ts";
import { PROJECT_EVENT_ACTION } from "../api/vocab.generated.ts";

const FRESH_READ = { bypassSharedRead: true } as const;

export type ProjectsStoreState = {
  /** Projects from the cache or registry. */
  projects: Project[];
  /** Registry read state. */
  registry: LoadState<null>;
};

export type SseBus = {
  onProjectEvent: (cb: (ev: ProjectEvent) => void) => () => void;
};

function parseTs(ts?: string | null): number {
  if (!ts) return 0;
  const n = Date.parse(ts);
  return Number.isFinite(n) ? n : 0;
}

function sortRecentFirst(projects: readonly Project[]): Project[] {
  return [...projects].sort(
    (a, b) => parseTs(b.last_opened_at) - parseTs(a.last_opened_at),
  );
}

function syncProjectOutsideRoots(
  next: readonly Project[],
  previous: readonly Project[] = [],
): void {
  const active = new Set<string>();
  for (const project of next) {
    active.add(project.id);
    if (project.outside_root_id) {
      recordOutsideRoot(project.id, project.outside_root_id);
    } else {
      clearOutsideRoot(project.id);
    }
  }
  for (const prior of previous) {
    if (!active.has(prior.id)) clearOutsideRoot(prior.id);
  }
}

export type ProjectsStoreOptions = {
  /** Captures a connection-generation guard so A -> B -> A client swaps invalidate in-flight reads. */
  captureClientGuard?: (client: LycaonClient) => () => boolean;
};

export function createProjectsStore(
  getClient: () => LycaonClient | null,
  sse: SseBus,
  options?: ProjectsStoreOptions,
) {
  const [registryView, setRegistryView] = createStore<ProjectsStoreState>({
    projects: [],
    registry: unloaded<null>(),
  });
  // Project events and optimistic edits can arrive in the same JavaScript turn.
  const state: ProjectsStoreState = {
    get projects() {
      void registryView.projects;
      return snapshot(registryView).projects;
    },
    get registry() {
      void registryView.registry;
      return snapshot(registryView).registry;
    },
  };
  let registryVersion = 0;
  let loadEpoch = 0;
  let clientEpoch = 0;
  let registryRead: object | undefined;
  let registryClient = getClient();
  const projectVersions = new Map<string, number>();
  const projectReads = new Map<string, object>();
  const freshProjectReads = new Set<string>();
  let freshRegistryRead = false;
  const edits = new Map<string, { latest: object; pending: Set<object> }>();

  function syncClient(client: LycaonClient): void {
    if (registryClient !== client) {
      registryClient = client;
      holds.clear();
      edits.clear();
      projectReads.clear();
      freshProjectReads.clear();
      freshRegistryRead = false;
      clientEpoch++;
      registryVersion++;
    }
  }

  function invalidateRegistry(): void {
    registryVersion++;
    freshRegistryRead = true;
  }

  // Versions fence reads already in this store. The next GET must also
  // bypass requests started by other callers before the change.
  function invalidateProject(id: string): void {
    const client = getClient();
    if (client) syncClient(client);
    invalidateRegistry();
    projectVersions.set(id, (projectVersions.get(id) ?? 0) + 1);
    freshProjectReads.add(id);
  }

  sse.onProjectEvent((event) => {
    if (event.action === PROJECT_EVENT_ACTION.DELETED) {
      drop(event.id);
      return;
    }
    if (event.project?.id !== event.id) invalidateProject(event.id);
    if (event.project) upsert(event.project);
  });

  /** A person's edit shown over host rows until the host answers it. */
  const holds = new Map<string, { patch: Partial<Project>; token: object; base: Project }>();

  function withHold(project: Project): Project {
    const hold = holds.get(project.id);
    if (!hold) return project;
    hold.base = project;
    return { ...project, ...hold.patch };
  }

  function upsert(project: Project): void {
    invalidateProject(project.id);
    install(withHold(project));
  }

  function install(project: Project): void {
    syncProjectOutsideRoots([project]);
    const without = state.projects.filter((p) => p.id !== project.id);
    const next = sortRecentFirst([project, ...without]);
    setRegistryView((draft) => { draft.projects = next; });
    if (isLoaded(state.registry)) {
      void syncCachedProjectsToDisk(next).catch(() => undefined);
    }
  }

  function drop(id: string): void {
    invalidateProject(id);
    projectReads.delete(id);
    holds.delete(id);
    edits.delete(id);
    clearOutsideRoot(id);
    const next = state.projects.filter((p) => p.id !== id);
    setRegistryView((draft) => { draft.projects = next; });
    if (isLoaded(state.registry)) {
      void syncCachedProjectsToDisk(next).catch(() => undefined);
    }
  }

  const api = {
    state,
    async hydrate() {
      const client = getClient();
      if (!client) {
        setRegistryView((draft) => {
          draft.registry = loadFailed(new Error("backend not connected"), draft.registry);
        });
        return;
      }
      await api.refresh(client).catch(() => undefined);
    },
    async refresh(client: LycaonClient): Promise<readonly Project[]> {
      const connection = getClient();
      if (connection && connection !== client) return state.projects;
      syncClient(client);
      const epoch = clientEpoch;
      const clientCurrent = options?.captureClientGuard?.(client);
      const replaced = registryRead !== undefined;
      const request = {};
      registryRead = request;
      const isCurrent = () =>
        registryRead === request &&
        getClient() === connection &&
        clientEpoch === epoch &&
        (clientCurrent ? clientCurrent() : true);
      try {
        let bypass = replaced;
        while (isCurrent()) {
          const version = registryVersion;
          if (freshRegistryRead) {
            freshRegistryRead = false;
            bypass = true;
          }
          try {
            const projects = bypass
              ? await client.listProjects(FRESH_READ)
              : await client.listProjects();
            if (!isCurrent()) return state.projects;
            // Re-read when events or local edits supersede the list snapshot.
            if (version !== registryVersion) {
              bypass = true;
              continue;
            }
            api.load(projects);
            return state.projects;
          } catch (err) {
            if (!isCurrent()) return state.projects;
            if (version !== registryVersion) {
              bypass = true;
              continue;
            }
            setRegistryView((draft) => { draft.registry = loadFailed(err, draft.registry); });
            throw err;
          }
        }
        return state.projects;
      } finally {
        if (registryRead === request) registryRead = undefined;
      }
    },
    async refreshProject(id: string): Promise<Project | undefined> {
      const client = getClient();
      if (!client || !api.byId(id)) return api.byId(id);
      syncClient(client);
      const epoch = clientEpoch;
      const clientCurrent = options?.captureClientGuard?.(client);
      const replaced = projectReads.has(id);
      const readToken = {};
      projectReads.set(id, readToken);
      const isCurrent = () =>
        getClient() === client &&
        clientEpoch === epoch &&
        (clientCurrent ? clientCurrent() : true) &&
        projectReads.get(id) === readToken &&
        api.byId(id) !== undefined;
      try {
        let bypass = replaced;
        while (isCurrent()) {
          const version = projectVersions.get(id) ?? 0;
          const loadedAt = loadEpoch;
          if (freshProjectReads.delete(id)) bypass = true;
          try {
            const project = bypass
              ? await client.getProject(id, FRESH_READ)
              : await client.getProject(id);
            if (!isCurrent()) return api.byId(id);
            if ((projectVersions.get(id) ?? 0) !== version || loadEpoch !== loadedAt) {
              bypass = true;
              continue;
            }
            // A completed row read can supersede a list, but is not a new edit.
            invalidateRegistry();
            install(withHold(project));
            return api.byId(id);
          } catch (err) {
            if (!isCurrent()) return api.byId(id);
            if ((projectVersions.get(id) ?? 0) !== version || loadEpoch !== loadedAt) {
              bypass = true;
              continue;
            }
            throw err;
          }
        }
        return api.byId(id);
      } finally {
        if (projectReads.get(id) === readToken) projectReads.delete(id);
      }
    },
    load(projects: readonly Project[]) {
      registryRead = undefined;
      registryVersion++;
      loadEpoch++;
      const previous = state.projects;
      const next = sortRecentFirst(projects.map(withHold));
      syncProjectOutsideRoots(next, previous);
      setRegistryView((draft) => {
        draft.projects = next;
        draft.registry = loaded(null);
      });
      void syncCachedProjectsToDisk(projects).catch(() => undefined);
    },
    /** Pending edits overlay host updates; the latest edit controls settlement. */
    async applyPatch(
      id: string,
      patch: Partial<Project>,
      send: () => Promise<Project>,
    ): Promise<void> {
      invalidateProject(id);
      const token = {};
      const operation = edits.get(id) ?? { latest: token, pending: new Set<object>() };
      operation.latest = token;
      operation.pending.add(token);
      edits.set(id, operation);
      const client = getClient();
      const current = api.byId(id);
      if (current) {
        const earlier = holds.get(id);
        holds.set(id, {
          patch: { ...earlier?.patch, ...patch }, token, base: earlier?.base ?? current,
        });
        install({ ...current, ...patch });
      }
      const isCurrent = () => edits.get(id) === operation && operation.latest === token && getClient() === client;
      try {
        const updated = await send();
        if (!isCurrent()) {
          const hold = holds.get(id);
          if (edits.get(id) === operation && getClient() === client && hold) {
            upsert(updated);
          }
          return;
        }
        holds.delete(id);
        upsert(updated);
      } catch (error) {
        const hold = holds.get(id);
        if (isCurrent() && hold?.token === token) {
          holds.delete(id);
          upsert(hold.base);
        }
        if (isCurrent()) {
          const pending = [...operation.pending].filter((entry) => entry !== token);
          const previous = pending[pending.length - 1];
          if (previous) operation.latest = previous;
        }
        throw error;
      } finally {
        operation.pending.delete(token);
        if (operation.pending.size === 0 && edits.get(id) === operation) edits.delete(id);
      }
    },
    seedFromSnapshot(cached: readonly CachedProject[]) {
      if (cached.length === 0) return;
      // Cached rows do not settle the registry.
      const seeded = sortRecentFirst(cached.map(cachedToProject));
      syncProjectOutsideRoots(seeded);
      setRegistryView((draft) => { draft.projects = seeded; });
    },
    recentFirst(): Project[] {
      return sortRecentFirst(state.projects);
    },
    byId(id: string): Project | undefined {
      return state.projects.find((p) => p.id === id);
    },
    summary(id: string): ProjectSummary | undefined {
      const p = api.byId(id);
      return p ? toProjectSummary(p) : undefined;
    },
    summaries(): ProjectSummary[] {
      return api.recentFirst().map(toProjectSummary);
    },
    upsert,
    drop,
  };

  return api;
}

export type ProjectsStore = ReturnType<typeof createProjectsStore>;
