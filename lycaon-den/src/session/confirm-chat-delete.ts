import type { LycaonClient } from "../api/client.ts";
import type { DeleteSessionOptions } from "../api/http-capabilities/sessions.ts";
import type { ProjectBackgroundProcess } from "../api/types.ts";
import { sessionTitle } from "../chat/session/session-title.ts";
import {
  confirmDestructive,
  type ConfirmDestructivePresenter,
  type ConfirmDestructiveRequest,
} from "../platform/interaction/confirm-dialog.ts";

export type ChatDeleteTarget = {
  sessionId: string;
  title?: string;
};

export type RunningCommandSummary = {
  process_id?: string;
  handle?: string;
  session_id?: string;
  session_title?: string;
  session_archived?: boolean;
  command?: string;
  ports?: readonly string[];
  root_id?: string;
};

export type ChatDeleteClient = Partial<
  Pick<
    LycaonClient,
    "listProjectBackgroundProcesses" | "listSessionBackgroundProcesses"
  >
>;

export type ChatDeleteConfirmOptions = {
  count?: number;
  chats?: readonly ChatDeleteTarget[];
  resolveChats?: () => readonly ChatDeleteTarget[];
  projectId?: string;
  client?: ChatDeleteClient | null;
  processes?: readonly RunningCommandSummary[];
  onOpenRunning?: () => void;
  isStale?: () => boolean;
  confirm?: ConfirmDestructivePresenter;
};

type ChatRunningQueryResult = {
  status: "known" | "unknown";
  processes: readonly RunningCommandSummary[];
};

/** Formats a command line and its listening ports for destructive confirmation dialogs. */
export function formatBackgroundCommandLine(
  command: string | undefined,
  ports?: readonly string[],
): string {
  const cmd = command?.trim() || "Background command";
  const cleanPorts = (ports ?? []).map((p) => p.trim()).filter(Boolean);
  return cleanPorts.length > 0 ? `${cmd} (${cleanPorts.join(", ")})` : cmd;
}

/** Formats a command line, ports, and owning chat title for project/root dialogs. */
export function formatBackgroundCommandWithChat(
  proc: RunningCommandSummary,
): string {
  const line = formatBackgroundCommandLine(proc.command, proc.ports);
  const title = sessionTitle(proc.session_title);
  const chatLabel = proc.session_archived ? `${title} (archived)` : title;
  return proc.session_id || proc.session_title ? `${line} — ${chatLabel}` : line;
}

export function runningCommandSignature(
  processes: readonly RunningCommandSummary[],
): string {
  return processes
    .map((p) => {
      const id = (p.process_id ?? p.handle ?? "").trim();
      const sid = (p.session_id ?? "").trim();
      const cmd = (p.command ?? "").trim();
      const ports = [...(p.ports ?? [])].map((port) => port.trim()).sort().join(",");
      return `${sid}:${id}:${cmd}:${ports}`;
    })
    .sort()
    .join("|");
}

export function sameRunningCommandList(
  a: readonly RunningCommandSummary[],
  b: readonly RunningCommandSummary[],
): boolean {
  return runningCommandSignature(a) === runningCommandSignature(b);
}

function chatTargetsSignature(chats: readonly ChatDeleteTarget[]): string {
  return [...new Set(chats.map((c) => c.sessionId.trim()).filter(Boolean))]
    .sort()
    .join("|");
}

function mergeRunningProcesses(
  prior: readonly RunningCommandSummary[],
  next: readonly RunningCommandSummary[],
): readonly RunningCommandSummary[] {
  if (prior.length === 0) return next;
  if (next.length === 0) return prior;
  const byKey = new Map<string, RunningCommandSummary>();
  for (const proc of prior) {
    byKey.set(runningCommandSignature([proc]), proc);
  }
  for (const proc of next) {
    byKey.set(runningCommandSignature([proc]), proc);
  }
  return [...byKey.values()];
}

function mergeRunningQuery(
  prior: ChatRunningQueryResult,
  next: ChatRunningQueryResult,
): ChatRunningQueryResult {
  if (next.status === "known") return next;
  return {
    status: "unknown",
    processes: mergeRunningProcesses(prior.processes, next.processes),
  };
}

async function queryChatRunningCommands(
  client: ChatDeleteClient | null | undefined,
  projectId: string | undefined,
  chats: readonly ChatDeleteTarget[],
): Promise<ChatRunningQueryResult> {
  if (!client || chats.length === 0) {
    return { status: "known", processes: [] };
  }
  const uniqueChats: ChatDeleteTarget[] = [];
  const seenIds = new Set<string>();
  const titleBySession = new Map<string, string>();
  for (const chat of chats) {
    const sid = chat.sessionId.trim();
    if (!sid) continue;
    if (chat.title) titleBySession.set(sid, chat.title);
    if (!seenIds.has(sid)) {
      seenIds.add(sid);
      uniqueChats.push({ sessionId: sid, title: chat.title });
    }
  }
  if (seenIds.size === 0) {
    return { status: "known", processes: [] };
  }

  const pid = projectId?.trim();
  let fellBackFromProjectList = false;
  if (pid && typeof client.listProjectBackgroundProcesses === "function") {
    try {
      const resp = await client.listProjectBackgroundProcesses(pid);
      const processes = (resp.processes ?? [])
        .filter((proc) => proc.running && seenIds.has(proc.session_id))
        .map((proc) => ({
          ...proc,
          session_title:
            proc.session_title || titleBySession.get(proc.session_id),
        }));
      return { status: "known", processes };
    } catch {
      // Fall through to per-session fallback if available; otherwise report unknown.
      if (typeof client.listSessionBackgroundProcesses !== "function") {
        return { status: "unknown", processes: [] };
      }
      fellBackFromProjectList = true;
    }
  }

  if (typeof client.listSessionBackgroundProcesses === "function") {
    const collected: RunningCommandSummary[] = [];
    let allSucceeded = true;
    for (const chat of uniqueChats) {
      try {
        const list = await client.listSessionBackgroundProcesses(chat.sessionId);
        for (const proc of list ?? []) {
          if (!proc.running) continue;
          collected.push({
            process_id: proc.process_id,
            session_id: chat.sessionId,
            session_title: titleBySession.get(chat.sessionId) ?? chat.title,
            command: (proc as { command?: string }).command,
          });
        }
      } catch {
        allSucceeded = false;
      }
    }
    // Per-session fallback omits worker-child commands, so keep status unknown.
    return {
      status: allSucceeded && !fellBackFromProjectList ? "known" : "unknown",
      processes: collected,
    };
  }

  return { status: "unknown", processes: [] };
}

function buildChatDeleteConfirmRequest(options: {
  count: number;
  chats?: readonly ChatDeleteTarget[];
  processes: readonly RunningCommandSummary[];
  uncertainty?: boolean;
  onOpenRunning?: () => void;
  onRetry?: () => void;
}): ConfirmDestructiveRequest {
  const count = Math.max(1, options.count);
  const processes = options.processes;
  const uncertain = Boolean(options.uncertainty);

  if (processes.length === 0 && !uncertain) {
    return {
      message:
        count === 1
          ? "Delete this chat and its full history? This cannot be undone."
          : `Delete ${count} chats and their full history? This cannot be undone.`,
      title: count === 1 ? "Delete chat" : "Delete chats",
      okLabel: count === 1 ? "Delete" : `Delete ${count}`,
    };
  }

  const lines: string[] = [
    count === 1
      ? "Delete this chat and its full history? This cannot be undone."
      : `Delete ${count} chats and their full history? This cannot be undone.`,
  ];

  if (uncertain) {
    lines.push(
      count === 1
        ? "Could not verify whether background commands are running in this chat. Any running commands will stop when the chat is deleted."
        : "Could not verify whether background commands are running in these chats. Any running commands will stop when these chats are deleted.",
    );
  }

  if (processes.length > 0) {
    if (count === 1) {
      lines.push(
        processes.length === 1
          ? "1 background command is running in this chat and will stop when the chat is deleted:"
          : `${processes.length} background commands are running in this chat and will stop when the chat is deleted:`,
        ...processes.map(
          (proc) => `• ${formatBackgroundCommandLine(proc.command, proc.ports)}`,
        ),
      );
    } else {
      const titleBySession = new Map<string, string>();
      for (const chat of options.chats ?? []) {
        titleBySession.set(chat.sessionId, sessionTitle(chat.title));
      }
      const groups = new Map<string, { title: string; items: RunningCommandSummary[] }>();
      for (const proc of processes) {
        const sid = proc.session_id ?? "";
        let group = groups.get(sid);
        if (!group) {
          group = {
            title:
              titleBySession.get(sid) ??
              sessionTitle(proc.session_title),
            items: [],
          };
          groups.set(sid, group);
        }
        group.items.push(proc);
      }

      lines.push(
        processes.length === 1
          ? "1 background command is running and will stop when these chats are deleted:"
          : `${processes.length} background commands are running and will stop when these chats are deleted:`,
      );
      for (const group of groups.values()) {
        lines.push(`${group.title}:`);
        for (const proc of group.items) {
          lines.push(`• ${formatBackgroundCommandLine(proc.command, proc.ports)}`);
        }
      }
    }
  }

  const okLabel = uncertain
    ? processes.length > 0
      ? "Delete and stop anyway"
      : "Delete anyway"
    : "Delete and stop";

  return {
    title: count === 1 ? "Delete chat" : "Delete chats",
    message: lines.join("\n"),
    okLabel,
    ...(options.onOpenRunning ? { onOpenRunning: options.onOpenRunning } : {}),
    ...(options.onRetry
      ? { onRetry: options.onRetry, retryLabel: "Retry check" }
      : {}),
  };
}

export type ChatDeleteAdmission =
  | {
      mode: "reviewed";
      expectedBySession: ReadonlyMap<string, readonly string[]>;
    }
  | {
      mode: "uncertain";
    };

export function deleteSessionAdmissionFor(
  admission: ChatDeleteAdmission,
  sessionId: string,
): DeleteSessionOptions {
  if (admission.mode === "uncertain") {
    return { backgroundAdmission: "uncertain" };
  }
  return {
    backgroundAdmission: "reviewed",
    expectedBackgroundProcesses: admission.expectedBySession.get(sessionId) ?? [],
  };
}

function buildReviewedAdmission(
  chats: readonly ChatDeleteTarget[],
  processes: readonly RunningCommandSummary[],
): ChatDeleteAdmission {
  const bySession = new Map<string, Set<string>>();
  for (const chat of chats) {
    const sid = chat.sessionId.trim();
    if (sid) bySession.set(sid, new Set<string>());
  }
  for (const proc of processes) {
    const sid = (proc.session_id ?? "").trim();
    const handle = (proc.process_id ?? proc.handle ?? "").trim();
    if (!sid || !handle) continue;
    let handles = bySession.get(sid);
    if (!handles) {
      handles = new Set<string>();
      bySession.set(sid, handles);
    }
    handles.add(handle);
  }
  const expectedBySession = new Map<string, readonly string[]>();
  for (const [sid, handles] of bySession) {
    expectedBySession.set(sid, [...handles].sort());
  }
  return { mode: "reviewed", expectedBySession };
}

/** Confirm for the one destructive chat verb and return the host admission snapshot. */
export async function confirmChatDeleteWithAdmission(
  input: ChatDeleteConfirmOptions,
): Promise<ChatDeleteAdmission | null> {
  const readChats = (): readonly ChatDeleteTarget[] =>
    input.resolveChats ? input.resolveChats() : (input.chats ?? []);

  let chats = readChats();
  let count = input.resolveChats
    ? Math.max(1, chats.length)
    : (input.count ?? Math.max(1, chats.length));
  const confirm = input.confirm ?? confirmDestructive;
  const hasLiveQuery =
    Boolean(input.client) &&
    chats.length > 0 &&
    (typeof input.client?.listProjectBackgroundProcesses === "function" ||
      typeof input.client?.listSessionBackgroundProcesses === "function");

  let snapshot: ChatRunningQueryResult = input.processes
    ? { status: "known", processes: input.processes }
    : hasLiveQuery
      ? await queryChatRunningCommands(input.client, input.projectId, chats)
      : { status: "known", processes: [] };

  if (input.isStale?.()) return null;

  for (;;) {
    if (input.isStale?.()) return null;
    const shownTargets = chatTargetsSignature(chats);
    let retryRequested = false;
    const ok = await confirm(
      buildChatDeleteConfirmRequest({
        count,
        chats,
        processes: snapshot.processes,
        uncertainty: snapshot.status === "unknown",
        onOpenRunning: input.onOpenRunning,
        onRetry:
          snapshot.status === "unknown" && hasLiveQuery
            ? () => {
                retryRequested = true;
              }
            : undefined,
      }),
    );

    if (input.isStale?.()) return null;

    if (retryRequested) {
      const nextChats = readChats();
      const targetsChanged = chatTargetsSignature(nextChats) !== shownTargets;
      chats = nextChats;
      if (input.resolveChats) count = Math.max(1, chats.length);
      if (chats.length === 0) return null;
      const retried = await queryChatRunningCommands(
        input.client,
        input.projectId,
        chats,
      );
      if (input.isStale?.()) return null;
      snapshot = targetsChanged
        ? retried
        : mergeRunningQuery(snapshot, retried);
      continue;
    }

    if (!ok) return null;

    const latestChats = readChats();
    if (chatTargetsSignature(latestChats) !== shownTargets) {
      chats = latestChats;
      if (input.resolveChats) count = Math.max(1, chats.length);
      if (chats.length === 0) return null;
      snapshot = hasLiveQuery
        ? await queryChatRunningCommands(input.client, input.projectId, chats)
        : { status: "known", processes: [] };
      if (input.isStale?.()) return null;
      continue;
    }

    if (!hasLiveQuery) {
      return snapshot.status === "unknown"
        ? { mode: "uncertain" }
        : buildReviewedAdmission(chats, snapshot.processes);
    }

    const latest = await queryChatRunningCommands(
      input.client,
      input.projectId,
      chats,
    );
    if (input.isStale?.()) return null;

    if (snapshot.status === "known") {
      if (
        latest.status === "known" &&
        sameRunningCommandList(snapshot.processes, latest.processes)
      ) {
        return buildReviewedAdmission(chats, latest.processes);
      }
      snapshot = mergeRunningQuery(snapshot, latest);
      continue;
    }

    // User explicitly confirmed from an uncertain prompt ("Delete anyway").
    const merged = mergeRunningQuery(snapshot, latest);
    if (
      latest.status === "known" &&
      !sameRunningCommandList(snapshot.processes, latest.processes)
    ) {
      snapshot = latest;
      continue;
    }
    if (
      latest.status === "unknown" &&
      !sameRunningCommandList(snapshot.processes, merged.processes)
    ) {
      snapshot = merged;
      continue;
    }
    return latest.status === "known"
      ? buildReviewedAdmission(chats, latest.processes)
      : { mode: "uncertain" };
  }
}

/** Confirm for the one destructive chat verb. */
export async function confirmChatDelete(
  input: number | ChatDeleteConfirmOptions = 1,
): Promise<boolean> {
  if (typeof input === "number") {
    return confirmDestructive(
      buildChatDeleteConfirmRequest({ count: input, processes: [] }),
    );
  }
  return (await confirmChatDeleteWithAdmission(input)) !== null;
}

export type { ProjectBackgroundProcess };
