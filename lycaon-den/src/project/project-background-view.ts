import type { ProjectBackgroundProcess } from "../api/types.ts";

export type ProjectBackgroundChatGroup = {
  readonly sessionId: string;
  readonly sessionTitle?: string;
  readonly sessionArchived: boolean;
  readonly processes: readonly ProjectBackgroundProcess[];
};

export type ProjectBackgroundView = {
  readonly projectId: string;
  readonly hydrated: boolean;
  readonly loading: boolean;
  readonly error: string | null;
  readonly runningCount: number;
  readonly runningGroups: readonly ProjectBackgroundChatGroup[];
  readonly recentlyEnded: readonly ProjectBackgroundProcess[];
  readonly stoppingIds: ReadonlySet<string>;
  readonly stopErrors: ReadonlyMap<string, string>;
};

/** What the store holds for one project, as far as the view reads it. */
type ProjectBackgroundRows = {
  readonly processes: ReadonlyMap<string, ProjectBackgroundProcess>;
  readonly hydrated: boolean;
  readonly loading: boolean;
  readonly error: string | null;
  readonly stoppingIds: ReadonlySet<string>;
  readonly stopErrors: ReadonlyMap<string, string>;
};

const MAX_RECENTLY_ENDED = 32;
const EMPTY_SET: ReadonlySet<string> = new Set();
const EMPTY_MAP: ReadonlyMap<string, string> = new Map();

export function emptyProjectBackgroundView(projectId: string): ProjectBackgroundView {
  return {
    projectId,
    hydrated: false,
    loading: false,
    error: null,
    runningCount: 0,
    runningGroups: [],
    recentlyEnded: [],
    stoppingIds: EMPTY_SET,
    stopErrors: EMPTY_MAP,
  };
}

function compareRunningProcesses(
  a: ProjectBackgroundProcess,
  b: ProjectBackgroundProcess,
): number {
  const byStart = a.started_at.localeCompare(b.started_at);
  if (byStart !== 0) return byStart;
  return a.process_id.localeCompare(b.process_id);
}

function compareEndedProcesses(
  a: ProjectBackgroundProcess,
  b: ProjectBackgroundProcess,
): number {
  const endA = a.ended_at ?? a.started_at;
  const endB = b.ended_at ?? b.started_at;
  const byEnd = endB.localeCompare(endA);
  if (byEnd !== 0) return byEnd;
  const byStart = b.started_at.localeCompare(a.started_at);
  if (byStart !== 0) return byStart;
  return a.process_id.localeCompare(b.process_id);
}

export function buildProjectBackgroundView(projectId: string, s: ProjectBackgroundRows): ProjectBackgroundView {
  const running: ProjectBackgroundProcess[] = [];
  const ended: ProjectBackgroundProcess[] = [];
  for (const proc of s.processes.values()) {
    if (proc.running) {
      running.push(proc);
    } else {
      ended.push(proc);
    }
  }
  running.sort(compareRunningProcesses);
  ended.sort(compareEndedProcesses);

  const groupsBySession = new Map<
    string,
    {
      sessionId: string;
      sessionTitle?: string;
      sessionArchived: boolean;
      processes: ProjectBackgroundProcess[];
    }
  >();
  for (const proc of running) {
    let group = groupsBySession.get(proc.session_id);
    if (!group) {
      group = {
        sessionId: proc.session_id,
        sessionTitle: proc.session_title,
        sessionArchived: proc.session_archived,
        processes: [],
      };
      groupsBySession.set(proc.session_id, group);
    } else {
      if (proc.session_title !== undefined) {
        group.sessionTitle = proc.session_title;
      }
      group.sessionArchived = proc.session_archived;
    }
    group.processes.push(proc);
  }

  return {
    projectId,
    hydrated: s.hydrated,
    loading: s.loading,
    error: s.error,
    runningCount: running.length,
    runningGroups: [...groupsBySession.values()],
    recentlyEnded: ended.slice(0, MAX_RECENTLY_ENDED),
    stoppingIds: new Set(s.stoppingIds),
    stopErrors: new Map(s.stopErrors),
  };
}
