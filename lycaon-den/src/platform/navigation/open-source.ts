// Contract: docs/source-navigation.md

import { outsideHostPath } from "../../files/source/outside-namespace.ts";
import { resolveCheckoutRootPath } from "../../files/source/files-checkout-scope.ts";
import { workerWorkspaceUnavailableError } from "../../files/source/worker-workspace-unavailable.ts";
import {
  resolveExactRootPath,
  resolveProjectFile,
  relativeUnderRoot,
  type ResolveProjectFileInput,
  type SourcePathAddress,
} from "../../api/project-path.ts";
import { beginSourceNavigation } from "./source-navigation-intent.ts";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { NavigationEntryKind, SourceDirListing } from "../../api/types.ts";
import { API_ERROR_CODE, NAVIGATION_ENTRY_KIND } from "../../api/vocab.generated.ts";

export type SourceNavigationAction = "open" | "reveal";
export type OpenSourceBufferIntent = "transient" | "permanent";
/** A navigation entry kind, or unknown until the host listing is asked. */
export type SourceEntryKind = NavigationEntryKind | "unknown";
export const SOURCE_ENTRY_KIND_UNKNOWN = "unknown" as const;
export const SOURCE_ENTRY_KIND_MISSING = "missing" as const;

export type OpenSourceLocationArgs = {
  projectId: string;
  action?: SourceNavigationAction;
  entryKind?: SourceEntryKind;
  /** Exact root+path address or display path to resolve against project roots. */
  address?: SourcePathAddress;
  fileId?: string;
  line?: number;
  /** 1-based caret column. */
  column?: number;
  /** Inclusive end line when opening a selection range. */
  endLine?: number;
  /** Worker overlay containing the path. */
  jobId?: string;
  /** Worker workspace key for a worker's own copy of the project. */
  workspaceKey?: string;
  /** Worker display label when opening a worker workspace file. */
  workerLabel?: string;
  /** Expected incarnation token for the worker workspace. */
  expectedIncarnation?: string;
  /** Session whose family the host listing is resolved for. */
  sessionId?: string;
  /** Verified repository containing the checkout. */
  repoId?: string;
  /** Verified registered checkout containing the path. */
  worktreeId?: string;
  /** Durable branch identity for a linked checkout ("worktree:<uuid>"). */
  branchId?: string;
  /** Selects the target checkout in window inspection state before opening. */
  selectCheckout?: boolean;
  /** Buffer lifetime for internal opens. */
  intent: OpenSourceBufferIntent;
  /** Keyboard attention moves to the opened editor. */
  focus?: boolean;
};

export type OpenSourceRequest = {
  projectId: string;
  path: string;
  absolutePath: string;
  rootId: string;
  fileId?: string;
  line?: number;
  column?: number;
  endLine?: number;
  jobId?: string;
  workspaceKey?: string;
  workerLabel?: string;
  expectedIncarnation?: string;
  repoId?: string;
  worktreeId?: string;
  branchId?: string;
  selectCheckout?: boolean;
  intent: OpenSourceBufferIntent;
  /** Keyboard attention moves to the opened editor. */
  focus?: boolean;
};

export type RevealSourceRequest = Pick<OpenSourceRequest, "projectId" | "rootId" | "path" | "absolutePath" | "workspaceKey" | "repoId" | "worktreeId" | "selectCheckout"> & {
  action: "reveal";
  entryKind: NavigationEntryKind;
};
export type SourceNavigationRequest = OpenSourceRequest | RevealSourceRequest;
export type OpenSourceSink = (req: SourceNavigationRequest) => void;

export type OpenSourceProjectLookup = (
  projectId: string,
) => (ResolveProjectFileInput & { outsideRootId?: string }) | undefined;

type OpenSourceRejectedKind = "worker_outside_tree" | "lookup_failed";

export type OpenSourceLocationResult =
  | { status: "opened-in-app" }
  | { status: "superseded" }
  | { status: "rejected"; reason: string; kind?: OpenSourceRejectedKind; error?: unknown }
  | { status: "noop"; reason: "no_path" | "no_project" | "resolve_failed" | "missing" };

let openSourceSink: OpenSourceSink | null = null;
let pendingOpen: { request: SourceNavigationRequest; current: () => boolean } | null = null;
let projectLookup: OpenSourceProjectLookup | null = null;

export type OpenSourceOptions = {
  lookup?: OpenSourceProjectLookup;
  client?: Pick<LycaonClient, "browseProjectSource" | "getProjectSource"> | null;
  intent?: ReturnType<typeof beginSourceNavigation>;
};

export function registerOpenSourceSink(sink: OpenSourceSink): () => void {
  openSourceSink = sink;
  if (pendingOpen) {
    const pending = pendingOpen;
    pendingOpen = null;
    if (pending.current()) sink(pending.request);
  }
  return () => {
    if (openSourceSink === sink) openSourceSink = null;
  };
}

export function registerOpenSourceProjectLookup(
  lookup: OpenSourceProjectLookup,
): () => void {
  projectLookup = lookup;
  return () => {
    if (projectLookup === lookup) projectLookup = null;
  };
}

function dispatchInApp(req: SourceNavigationRequest, current: () => boolean): void {
  if (openSourceSink) openSourceSink(req);
  else pendingOpen = { request: req, current };
}

export function lookupOpenSourceProjectRoots(
  projectId: string | undefined,
): readonly ResolveProjectFileInput["roots"][number][] {
  const pid = projectId?.trim();
  if (!pid) return [];
  return projectLookup?.(pid)?.roots ?? [];
}

export function resolveProjectPath(
  args: Pick<
    OpenSourceLocationArgs,
    "projectId" | "address" | "worktreeId"
  >,
  lookup?: OpenSourceProjectLookup,
):
  | {
      status: "resolved";
      target: Pick<
        OpenSourceRequest,
        "projectId" | "path" | "absolutePath" | "rootId"
      >;
    }
  | { status: "noop"; reason: "no_path" | "no_project" | "resolve_failed" } {
  const projectId = args.projectId.trim();
  const address = args.address;
  if (!address || !address.path) return { status: "noop", reason: "no_path" };
  if (!projectId) return { status: "noop", reason: "no_project" };
  const project = (lookup ?? projectLookup)?.(projectId);
  if (!project) return { status: "noop", reason: "no_project" };

  let resolved: ReturnType<typeof resolveExactRootPath>;
  let root: ResolveProjectFileInput["roots"][number] | undefined;
  if (address.kind === "exact") {
    const rid = address.rootId.trim();
    if (!rid) return { status: "noop", reason: "resolve_failed" };
    if (rid === project.outsideRootId) {
      const outsidePath = address.path.replace(/^\/+/, "");
      return {
        status: "resolved",
        target: { projectId, path: outsidePath, absolutePath: outsideHostPath(outsidePath), rootId: rid },
      };
    }
    root = project.roots.find((candidate) => candidate.id === rid);
    if (!root) return { status: "noop", reason: "resolve_failed" };
    resolved = resolveExactRootPath(root, address);
  } else {
    const displayResolved = resolveProjectFile(
      { roots: project.roots, activeRootId: address.activeRootId?.trim() },
      address.path,
    );
    resolved = displayResolved;
    if (!("error" in displayResolved)) {
      root = project.roots.find((candidate) => candidate.id === displayResolved.rootId);
    }
  }
  if ("error" in resolved || !root) return { status: "noop", reason: "resolve_failed" };
  const relativePath = relativeUnderRoot(resolved.absolutePath, root.path);
  if (relativePath == null) return { status: "noop", reason: "resolve_failed" };
  const checkoutRoot = args.worktreeId?.trim()
    ? resolveCheckoutRootPath(projectId, resolved.rootId, args.worktreeId, root.path)
    : undefined;
  const absolutePath = checkoutRoot
    ? relativePath === "."
      ? checkoutRoot
      : `${checkoutRoot.replace(/\/+$/, "")}/${relativePath}`
    : resolved.absolutePath;
  return {
    status: "resolved",
    target: {
      projectId,
      path: relativePath,
      absolutePath,
      rootId: resolved.rootId,
    },
  };
}

export function resolveSourceRequest(
  args: OpenSourceLocationArgs,
  lookup?: OpenSourceProjectLookup,
):
  | { status: "resolved"; request: OpenSourceRequest }
  | { status: "noop"; reason: "no_path" | "no_project" | "resolve_failed" } {
  const workspaceKey = args.workspaceKey?.trim();
  const resolved = resolveProjectPath(args, lookup);
  let target: Pick<OpenSourceRequest, "projectId" | "path" | "absolutePath" | "rootId">;
  if (resolved.status === "noop") {
    const projectId = args.projectId.trim();
    if (
      !workspaceKey ||
      !projectId ||
      args.address?.kind !== "exact" ||
      !args.address.rootId.trim() ||
      !args.address.path
    ) {
      return resolved;
    }
    target = {
      projectId,
      rootId: args.address.rootId.trim(),
      path: args.address.path,
      absolutePath: args.address.path,
    };
  } else {
    target = resolved.target;
  }
  return {
    status: "resolved",
    request: {
      ...target,
      intent: args.intent,
      ...(args.fileId ? { fileId: args.fileId } : {}),
      ...(args.line != null ? { line: args.line } : {}),
      ...(args.column != null ? { column: args.column } : {}),
      ...(args.endLine != null ? { endLine: args.endLine } : {}),
      ...(args.jobId?.trim() ? { jobId: args.jobId.trim() } : {}),
      ...(workspaceKey ? { workspaceKey } : {}),
      ...(args.workerLabel?.trim() ? { workerLabel: args.workerLabel.trim() } : {}),
      ...(args.expectedIncarnation?.trim() ? { expectedIncarnation: args.expectedIncarnation.trim() } : {}),
      ...(args.repoId?.trim() ? { repoId: args.repoId.trim() } : {}),
      ...(args.worktreeId?.trim() ? { worktreeId: args.worktreeId.trim() } : {}),
      ...(args.branchId !== undefined ? { branchId: args.branchId } : {}),
      ...(args.selectCheckout ? { selectCheckout: true } : {}),
      ...(args.focus ? { focus: true } : {}),
    },
  };
}

/** What the host listing holds at a path; absent from the listing is missing. */
export type HostEntryKind = NavigationEntryKind | "missing";

export type SourceEntryKindRequest = Pick<OpenSourceRequest, "projectId" | "rootId" | "path" | "worktreeId" | "jobId" | "workspaceKey" | "expectedIncarnation"> & {
  sessionId?: string;
};

/** Asks the listing of the workspace holding the path (project or worker copy) for its entry kind. */
export async function sourceEntryKind(
  req: SourceEntryKindRequest,
  client?: OpenSourceOptions["client"],
): Promise<HostEntryKind> {
  // A worker path is addressed only by its workspace key, never through the project tree.
  if (req.jobId && !req.workspaceKey) throw workerWorkspaceUnavailableError();
  const path = req.path.replace(/\/+$/, "");
  if (path === "." || path === "") return "folder";
  if (!client) throw new Error("The host is unavailable. Try opening this path again after reconnecting.");
  const slash = path.lastIndexOf("/");
  const dir = slash < 0 ? "." : path.slice(0, slash);
  const name = path.slice(slash + 1);
  const scope = req.workspaceKey
    ? { workspaceKey: req.workspaceKey, ...(req.expectedIncarnation ? { expectedIncarnation: req.expectedIncarnation } : {}) }
    : req.worktreeId ? { worktreeId: req.worktreeId } : {};
  let entries: SourceDirListing["entries"];
  try {
    entries = (await client.browseProjectSource(req.projectId, { rootId: req.rootId, dir, ...scope }, req.sessionId)).entries;
  } catch (error) {
    // An absent parent folder holds no current entry.
    if (!isSourceNotFound(error)) throw error;
    entries = [];
  }
  const entry = entries.find((candidate) => candidate.name === name);
  if (entry) return entry.is_dir ? "folder" : "file";
  return absentEntryKind(req, path, client);
}

function isSourceNotFound(error: unknown): boolean {
  return error instanceof LycaonApiError && error.code === API_ERROR_CODE.SOURCE_NOT_FOUND;
}

/**
 * A path absent from the listing is a file only when the host's read answers for it, which it does for retained
 * deletion history. Worker workspaces keep no deletion history.
 */
async function absentEntryKind(
  req: SourceEntryKindRequest,
  path: string,
  client: NonNullable<OpenSourceOptions["client"]>,
): Promise<HostEntryKind> {
  if (req.workspaceKey) return "missing";
  try {
    await client.getProjectSource(req.projectId, path, {
      rootId: req.rootId, includeDeleted: true,
      ...(req.sessionId ? { sessionId: req.sessionId } : {}),
      ...(req.worktreeId ? { worktreeId: req.worktreeId } : {}),
    });
    return "file";
  } catch (error) {
    if (isSourceNotFound(error)) return "missing";
    throw error;
  }
}

const WORKER_OUTSIDE_TREE: OpenSourceLocationResult = {
  status: "rejected",
  kind: "worker_outside_tree",
  reason: "This location belongs to a worker workspace, outside the project tree.",
};

const HOST_ENTRY_KIND_MISSING = "missing" as const;

function resolveAddressedEntryKind(path: string, entryKind?: SourceEntryKind): SourceEntryKind {
  if (path === ".") return "folder";
  if (entryKind === undefined) return "file";
  switch (entryKind) {
    case NAVIGATION_ENTRY_KIND.FILE:
    case NAVIGATION_ENTRY_KIND.FOLDER:
    case SOURCE_ENTRY_KIND_UNKNOWN:
      return entryKind;
    default:
      entryKind satisfies never;
      return SOURCE_ENTRY_KIND_UNKNOWN;
  }
}

/** Opens paths resolved inside attached roots or the project's outside namespace. */
export async function openSourceLocation(
  args: OpenSourceLocationArgs,
  options?: OpenSourceOptions,
): Promise<OpenSourceLocationResult> {
  const navigation = options?.intent ?? beginSourceNavigation();
  if (!navigation.current()) return { status: "superseded" };
  const resolved = resolveSourceRequest(args, options?.lookup);
  if (resolved.status === "noop") {
    return { status: "noop", reason: resolved.reason };
  }
  const req = resolved.request;
  // Resolution normalizes every root path to "."; an absent kind addresses a file.
  let entryKind: SourceEntryKind = resolveAddressedEntryKind(req.path, args.entryKind);
  const worker = Boolean(req.jobId || req.workspaceKey);
  if (worker && args.action === "reveal") return WORKER_OUTSIDE_TREE;
  if (entryKind === SOURCE_ENTRY_KIND_UNKNOWN) {
    let hostKind: HostEntryKind;
    try {
      hostKind = await sourceEntryKind({ ...req, ...(args.sessionId ? { sessionId: args.sessionId } : {}) }, options?.client);
    } catch (error) {
      if (!navigation.current()) return { status: "superseded" };
      return {
        status: "rejected",
        kind: "lookup_failed",
        reason: error instanceof Error ? error.message : "Could not resolve this source path.",
        error,
      };
    }
    if (!navigation.current()) return { status: "superseded" };
    if (hostKind === HOST_ENTRY_KIND_MISSING) return { status: "noop", reason: "missing" };
    entryKind = hostKind;
  }
  if (worker && entryKind === NAVIGATION_ENTRY_KIND.FOLDER) return WORKER_OUTSIDE_TREE;

  if (args.action === "reveal" || entryKind === NAVIGATION_ENTRY_KIND.FOLDER) {
    dispatchInApp({
      action: "reveal",
      projectId: req.projectId,
      rootId: req.rootId,
      path: req.path,
      absolutePath: req.absolutePath,
      entryKind,
      ...(req.workspaceKey ? { workspaceKey: req.workspaceKey } : {}),
      ...(req.repoId ? { repoId: req.repoId } : {}),
      ...(req.worktreeId ? { worktreeId: req.worktreeId } : {}),
      ...(req.selectCheckout ? { selectCheckout: true } : {}),
    }, navigation.current);
    return { status: "opened-in-app" };
  }

  dispatchInApp(req, navigation.current);
  return { status: "opened-in-app" };
}

export function resetOpenSourceForTests(): void {
  beginSourceNavigation();
  openSourceSink = null;
  pendingOpen = null;
  projectLookup = null;
}
