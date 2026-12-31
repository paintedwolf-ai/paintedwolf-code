import { createSignal, type Signal } from "solid-js";
import type { SourceChatLocation } from "../../api/types.ts";

export type ChatLocationsStatus = "pending" | "ready" | "failed";

// Tree addresses use location IDs. History uses the outside namespace.
const locationsByProject = new Map<string, readonly SourceChatLocation[]>();
const locationVersions = new Map<string, Signal<number>>();
const locationsStateByProject = new Map<string, { chatId?: string; status: ChatLocationsStatus; epoch: number }>();
const epochs = new Map<string, number>();
const [epochsVersion, bumpEpochsVersion] = createSignal(0);

function locationVersionSignal(projectId: string): Signal<number> {
  let entry = locationVersions.get(projectId);
  if (!entry) {
    entry = createSignal(0);
    locationVersions.set(projectId, entry);
  }
  return entry;
}

export function recordChatLocations(
  projectId: string,
  locations: readonly SourceChatLocation[],
  state?: { chatId?: string; settled?: boolean; failed?: boolean },
): void {
  const current = locationsByProject.get(projectId) ?? [];
  const epoch = epochs.get(projectId) ?? 0;
  const status: ChatLocationsStatus = state
    ? state.failed ? "failed" : state.settled ? "ready" : "pending"
    : locations.length > 0 ? "ready" : "pending";
  const chatId = state ? state.chatId : locations.length > 0 ? locations[0]?.session_id : undefined;
  const nextState = { chatId, status, epoch };
  const prevState = locationsStateByProject.get(projectId);
  const sameLocations = current === locations || JSON.stringify(current) === JSON.stringify(locations);
  const sameState =
    prevState?.chatId === nextState.chatId &&
    prevState?.status === nextState.status &&
    prevState?.epoch === nextState.epoch;
  if (sameLocations && sameState) return;
  locationsByProject.set(projectId, locations);
  if (nextState.status !== "pending" || nextState.chatId !== undefined) {
    locationsStateByProject.set(projectId, nextState);
  } else {
    locationsStateByProject.delete(projectId);
  }
  locationVersionSignal(projectId)[1](value => value + 1);
}

export function chatLocationsStatus(projectId: string, chatId?: string): ChatLocationsStatus {
  locationVersionSignal(projectId)[0]();
  epochsVersion();
  const entry = locationsStateByProject.get(projectId);
  if (!entry || entry.status === "pending") return "pending";
  if (entry.epoch !== (epochs.get(projectId) ?? 0)) return "pending";
  const ownsChat = chatId === undefined ? entry.chatId === undefined : entry.chatId === chatId;
  return ownsChat ? entry.status : "pending";
}

function chatLocations(projectId: string): readonly SourceChatLocation[] {
  locationVersionSignal(projectId)[0]();
  return locationsByProject.get(projectId) ?? [];
}

export function chatLocationsVersion(projectId: string): number {
  return locationVersionSignal(projectId)[0]();
}

export function chatLocation(projectId: string, rootId: string): SourceChatLocation | undefined {
  return chatLocations(projectId).find((location) => location.id === rootId);
}

export function chatLocationsEpoch(projectId: string): number {
  epochsVersion();
  return epochs.get(projectId) ?? 0;
}

export function refreshChatLocations(projectId: string): void {
  epochs.set(projectId, (epochs.get(projectId) ?? 0) + 1);
  bumpEpochsVersion(value => value + 1);
}

function parentPath(path: string): string {
  const slash = path.lastIndexOf("/");
  return slash < 0 ? "" : path.slice(0, slash);
}

function baseName(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}

// An exact-file root displays the containing folder.
function locationLedgerPath(location: SourceChatLocation, path: string): string {
  if (location.kind === "file") return path === "." ? parentPath(location.anchor) : location.anchor;
  return path === "." ? location.anchor : `${location.anchor}/${path}`;
}

/** The row under a location that names an outside path, or undefined when it is not covered. */
export function locationRowPath(location: SourceChatLocation, outsidePath: string): string | undefined {
  if (location.kind === "file") return outsidePath === location.anchor ? baseName(location.anchor) : undefined;
  if (outsidePath === location.anchor) return ".";
  return outsidePath.startsWith(`${location.anchor}/`) ? outsidePath.slice(location.anchor.length + 1) : undefined;
}

/** Display label for an outside path under a known chat location, e.g. `@scratch/notes/plan.md`. */
export function chatLocationDisplayPath(projectId: string, outsidePath: string): string | undefined {
  const locations = chatLocations(projectId);
  for (const location of locations) {
    if (!location.label) continue;
    const row = locationRowPath(location, outsidePath);
    if (row === undefined) continue;
    return row === "." ? location.label : `${location.label}/${row}`;
  }
  return undefined;
}

/** Source history's address for a tree row; project rows pass through. */
export function ledgerAddress(projectId: string, outsideRootId: string | undefined, rootId: string, path: string): { rootId: string; path: string } {
  const location = chatLocation(projectId, rootId);
  if (!location || !outsideRootId) return { rootId, path };
  return { rootId: outsideRootId, path: locationLedgerPath(location, path) };
}

/** The tree row for a source-history address; outside paths no location covers have none. */
export function treeAddress(projectId: string, outsideRootId: string | undefined, rootId: string, path: string): { rootId: string; path: string } | undefined {
  if (!outsideRootId || rootId !== outsideRootId) return { rootId, path };
  const locations = chatLocations(projectId);
  const exact = locations.find(location => location.kind === "file" && location.anchor === path);
  if (exact) return { rootId: exact.id, path: baseName(exact.anchor) };
  for (const location of locations) {
    const row = locationRowPath(location, path);
    if (row !== undefined) return { rootId: location.id, path: row };
  }
  return undefined;
}

/** The location row the host opens for an outside file, or undefined when no shown location covers it. */
export function outsideFileRow(
  projectId: string,
  outsideRootId: string | undefined,
  file: { rootId: string; path: string; locationId?: string },
): { locationId: string; path: string } | undefined {
  const locationId = file.locationId ??
    (file.rootId === outsideRootId ? treeAddress(projectId, outsideRootId, file.rootId, file.path)?.rootId : undefined);
  const location = locationId === undefined ? undefined : chatLocation(projectId, locationId);
  const path = location && locationRowPath(location, file.path);
  return location && path ? { locationId: location.id, path } : undefined;
}
